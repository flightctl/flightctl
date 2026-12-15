package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const maxRevocationReasonCharacters = 1024

type RevokeOptions struct {
	GlobalOptions
	Reason string
	Yes    bool
}

// revokeStreams bundles the streams used by the revoke command. The prompt is
// written separately so it does not mix with command output.
type revokeStreams struct {
	confirm confirmStreams
	result  io.Writer
}

func DefaultRevokeOptions() *RevokeOptions {
	return &RevokeOptions{
		GlobalOptions: DefaultGlobalOptions(),
	}
}

func NewCmdRevoke() *cobra.Command {
	o := DefaultRevokeOptions()
	cmd := &cobra.Command{
		Use:   "revoke (TYPE/NAME | TYPE NAME)",
		Short: "Revoke an issued enrollment credential.",
		Long: `Revoke an issued enrollment credential.

Before revoking, the command reports how many devices use the credential and asks
for confirmation. Revocation blocks new enrollment with the credential, denies
pending Enrollment Requests bound to it, and flags devices admitted with it. It
does not evict devices or stop management certificate renewal.`,
		Example: `  # Revoke an enrollment credential CSR
  flightctl revoke csr/my-enrollment-credential --reason "device compromised"

  # Use the type and name as separate arguments
  flightctl revoke certificatesigningrequest my-enrollment-credential --reason "device compromised"

  # Skip the confirmation prompt, for example in automation
  flightctl revoke csr/my-enrollment-credential --reason "device compromised" --yes`,
		Args: cobra.RangeArgs(1, 2),
		ValidArgsFunction: KindNameAutocomplete{
			Options:            o,
			AllowMultipleNames: false,
			AllowedKinds:       []ResourceKind{CertificateSigningRequestKind},
		}.ValidArgsFunction,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Complete(cmd, args); err != nil {
				return err
			}
			if err := o.Validate(args); err != nil {
				return err
			}
			return o.Run(cmd.Context(), revokeStreams{
				confirm: confirmStreams{in: cmd.InOrStdin(), out: cmd.ErrOrStderr()},
				result:  cmd.OutOrStdout(),
			}, args)
		},
		SilenceUsage: true,
	}
	o.Bind(cmd.Flags())
	// MarkFlagRequired only fails when the flag is undefined; "reason" is bound above.
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func (o *RevokeOptions) Bind(fs *pflag.FlagSet) {
	o.GlobalOptions.Bind(fs)
	fs.StringVarP(&o.Reason, "reason", "r", o.Reason, "Security reason for revoking the enrollment credential.")
	fs.BoolVarP(&o.Yes, "yes", "y", o.Yes, "Skip the confirmation prompt")
}

func (o *RevokeOptions) Complete(cmd *cobra.Command, args []string) error {
	return o.GlobalOptions.Complete(cmd, args)
}

func (o *RevokeOptions) Validate(args []string) error {
	if err := o.GlobalOptions.Validate(args); err != nil {
		return err
	}

	kind, name, err := parseAndValidateKindNameFromArgsSingle(args)
	if err != nil {
		return err
	}

	if kind != CertificateSigningRequestKind {
		return fmt.Errorf("kind must be %s", CertificateSigningRequestKind)
	}

	if len(name) == 0 {
		return fmt.Errorf("specify a specific certificate signing request to revoke")
	}
	if errs := validation.ValidateResourceName(&name); len(errs) > 0 {
		return fmt.Errorf("invalid certificate signing request name %q: %w", name, errors.Join(errs...))
	}

	reason := strings.TrimSpace(o.Reason)
	if len(reason) == 0 {
		return fmt.Errorf("--reason is required to revoke a certificate signing request")
	}
	if utf8.RuneCountInString(reason) > maxRevocationReasonCharacters {
		return fmt.Errorf("--reason must be at most %d characters", maxRevocationReasonCharacters)
	}

	return nil
}

func (o *RevokeOptions) Run(ctx context.Context, streams revokeStreams, args []string) error {
	c, err := o.BuildClient()
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		return err
	}
	defer c.Stop()

	_, name, err := parseAndValidateKindNameFromArgsSingle(args)
	if err != nil {
		return err
	}

	return o.revokeWithConfirmation(ctx, c.ClientWithResponses, name, streams)
}

// revokeWithConfirmation asks the user to confirm the revocation after reporting
// how many devices use the credential, unless --yes skips the prompt.
func (o *RevokeOptions) revokeWithConfirmation(ctx context.Context, c *apiclient.ClientWithResponses, name string, streams revokeStreams) error {
	if !o.Yes {
		affectedDevices, err := o.countDevicesForConfirmation(ctx, c, name)
		if err != nil {
			return err
		}
		if err := confirmWithIO(revokeConfirmPrompt(name, affectedDevices), streams.confirm); err != nil {
			return err
		}
	}

	revokeCtx, cancel := o.WithTimeout(ctx)
	defer cancel()
	return o.revoke(revokeCtx, c, name, streams.result)
}

// countDevicesForConfirmation verifies that the target CSR exists and is issued,
// then counts the devices that use it. The request timeout covers only these
// calls, not the time the user spends at the prompt.
func (o *RevokeOptions) countDevicesForConfirmation(ctx context.Context, c *apiclient.ClientWithResponses, name string) (int64, error) {
	requestCtx, cancel := o.WithTimeout(ctx)
	defer cancel()

	if err := verifyRevocationTarget(requestCtx, c, name); err != nil {
		return 0, err
	}
	return countDevicesUsingEnrollmentCredential(requestCtx, c, name)
}

// verifyRevocationTarget distinguishes a nonexistent or unissued CSR from a
// valid credential that is used by zero devices.
func verifyRevocationTarget(ctx context.Context, c *apiclient.ClientWithResponses, name string) error {
	response, err := c.GetCertificateSigningRequestWithResponse(ctx, name)
	if err != nil {
		return fmt.Errorf("reading certificate signing request %s: %w", name, err)
	}
	if response.StatusCode() != http.StatusOK {
		return &CLIError{
			Context: fmt.Sprintf("reading certificate signing request %s: failed", name),
			Err:     &APIError{Status: ParseStatusFromBody(response.Body)},
		}
	}
	if response.JSON200 == nil {
		return fmt.Errorf("reading certificate signing request %s: empty response", name)
	}
	if response.JSON200.Status == nil || response.JSON200.Status.Certificate == nil || len(*response.JSON200.Status.Certificate) == 0 {
		return fmt.Errorf("certificate signing request %s is not an issued enrollment credential", name)
	}
	return nil
}

// countDevicesUsingEnrollmentCredential returns the number of devices whose
// enrollment request references the given credential. The server reports how
// many items follow the returned page, so asking for one item and adding
// remainingItemCount gives the exact total without downloading every device.
// Older or filtered responses may omit that count; in that case, follow the
// continuation token within the same request timeout.
func countDevicesUsingEnrollmentCredential(ctx context.Context, c *apiclient.ClientWithResponses, name string) (int64, error) {
	selector := fmt.Sprintf("enrollmentCertificateName=%s", name)
	limit := int32(1)
	page, err := listDevicesForRevocationCount(ctx, c, name, &api.ListDevicesParams{
		FieldSelector: &selector,
		Limit:         &limit,
	})
	if err != nil {
		return 0, err
	}

	count := int64(len(page.Items))
	continueToken := page.Metadata.Continue
	if continueToken == nil || *continueToken == "" {
		return count, nil
	}
	if remaining := page.Metadata.RemainingItemCount; remaining != nil && *remaining > 0 {
		return count + *remaining, nil
	}

	limit = int32(maxRequestLimit)
	for continueToken != nil && *continueToken != "" {
		page, err := listDevicesForRevocationCount(ctx, c, name, &api.ListDevicesParams{
			FieldSelector: &selector,
			Limit:         &limit,
			Continue:      continueToken,
		})
		if err != nil {
			return 0, err
		}
		count += int64(len(page.Items))
		continueToken = page.Metadata.Continue
	}
	return count, nil
}

func listDevicesForRevocationCount(ctx context.Context, c *apiclient.ClientWithResponses, name string, params *api.ListDevicesParams) (*api.DeviceList, error) {
	response, err := c.ListDevicesWithResponse(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("counting devices that use enrollment credential %s: %w", name, err)
	}
	if response.StatusCode() != http.StatusOK {
		return nil, &CLIError{
			Context: fmt.Sprintf("counting devices that use enrollment credential %s: failed", name),
			Err:     &APIError{Status: ParseStatusFromBody(response.Body)},
		}
	}
	if response.JSON200 == nil {
		return nil, fmt.Errorf("counting devices that use enrollment credential %s: empty response", name)
	}
	return response.JSON200, nil
}

// revokeConfirmPrompt describes the credential's current device association so
// the user can catch a mistyped credential name before continuing.
func revokeConfirmPrompt(name string, devices int64) string {
	switch devices {
	case 0:
		return fmt.Sprintf("Enrollment credential %q is not currently associated with any devices. Are you sure you want to continue?", name)
	case 1:
		return fmt.Sprintf("Enrollment credential %q is currently associated with 1 device. Are you sure you want to continue?", name)
	default:
		return fmt.Sprintf("Enrollment credential %q is currently associated with %d devices. Are you sure you want to continue?", name, devices)
	}
}

func (o *RevokeOptions) revoke(ctx context.Context, c *apiclient.ClientWithResponses, name string, out io.Writer) error {
	response, err := c.RevokeCertificateSigningRequestWithResponse(ctx, name, api.EnrollmentCertificateRevocationRequest{
		Reason: o.Reason,
	})
	if err != nil {
		return fmt.Errorf("revoking certificate signing request %s: %w", name, err)
	}

	if response.StatusCode() != http.StatusOK {
		return &CLIError{
			Context: fmt.Sprintf("revoking certificate signing request %s: failed", name),
			Err:     &APIError{Status: ParseStatusFromBody(response.Body)},
		}
	}

	_, err = fmt.Fprintf(out, "Revoked certificate signing request %q\n", name)
	return err
}
