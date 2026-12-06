package cli

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type DenyOptions struct {
	GlobalOptions

	Reason string
}

func DefaultDenyOptions() *DenyOptions {
	return &DenyOptions{
		GlobalOptions: DefaultGlobalOptions(),
	}
}

func NewCmdDeny() *cobra.Command {
	o := DefaultDenyOptions()
	cmd := &cobra.Command{
		Use:   "deny TYPE/NAME or TYPE NAME",
		Short: "Deny a certificate signing or enrollment request.",
		Example: `  # Deny an enrollment request with the default rejection reason
  flightctl deny enrollmentrequest/my-device

  # Deny an enrollment request with a custom rejection reason
  flightctl deny enrollmentrequest/my-device --reason "Suspected cloned identity"`,
		Args: cobra.RangeArgs(1, 2),
		ValidArgsFunction: KindNameAutocomplete{
			Options:            o,
			AllowMultipleNames: false,
			AllowedKinds:       []ResourceKind{EnrollmentRequestKind, CertificateSigningRequestKind},
		}.ValidArgsFunction,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Complete(cmd, args); err != nil {
				return err
			}
			if err := o.Validate(args); err != nil {
				return err
			}
			ctx, cancel := o.WithTimeout(cmd.Context())
			defer cancel()
			return o.Run(ctx, args)
		},
		SilenceUsage: true,
	}
	o.Bind(cmd.Flags())
	return cmd
}

func (o *DenyOptions) Bind(fs *pflag.FlagSet) {
	o.GlobalOptions.Bind(fs)

	fs.StringVarP(&o.Reason, "reason", "r", "", `Reason for rejecting the enrollment request. Defaults to "Manually rejected".`)
}

func (o *DenyOptions) Complete(cmd *cobra.Command, args []string) error {
	if err := o.GlobalOptions.Complete(cmd, args); err != nil {
		return err
	}

	return nil
}

func (o *DenyOptions) Validate(args []string) error {
	if err := o.GlobalOptions.Validate(args); err != nil {
		return err
	}

	kind, name, err := parseAndValidateKindNameFromArgsSingle(args)
	if err != nil {
		return err
	}

	if kind != EnrollmentRequestKind && kind != CertificateSigningRequestKind {
		return fmt.Errorf("kind must be either %s or %s", EnrollmentRequestKind, CertificateSigningRequestKind)
	}

	if len(name) == 0 {
		return fmt.Errorf("specify a specific request resource to deny")
	}

	if strings.TrimSpace(o.Reason) != "" && kind != EnrollmentRequestKind {
		return fmt.Errorf("reason only applies to rejecting an %s", EnrollmentRequestKind)
	}
	if _, err := validation.NormalizeEnrollmentRequestRejectionReason(o.Reason); err != nil {
		return fmt.Errorf("invalid --reason: %w", err)
	}

	return nil
}

func (o *DenyOptions) Run(ctx context.Context, args []string) error {
	c, err := o.BuildClient()
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		return err
	}
	defer c.Stop()

	kind, name, err := parseAndValidateKindNameFromArgsSingle(args)
	if err != nil {
		return err
	}

	var response interface{}
	var getResponse *apiclient.GetCertificateSigningRequestResponse

	switch {
	case kind == EnrollmentRequestKind:
		approval := api.EnrollmentRequestApproval{Approved: false}
		if reason := strings.TrimSpace(o.Reason); reason != "" {
			approval.Reason = &reason
		}
		httpResponse, err := c.ApproveEnrollmentRequest(ctx, name, approval)
		if err := processApprovalResponse(httpResponse, err, "denying", kind, name); err != nil {
			return err
		}
		// Older servers accept approved:false as a no-op, so only report
		// success after confirming the rejection was persisted.
		rejection, getErr := c.GetEnrollmentRequestWithResponse(ctx, name)
		if getErr != nil {
			return fmt.Errorf("verifying enrollment request rejection: %w", getErr)
		}
		if rejection.StatusCode() != http.StatusOK {
			return &CLIError{Context: fmt.Sprintf("verifying enrollment request %q", name), Err: &APIError{Status: ParseStatusFromBody(rejection.Body)}}
		}
		if rejection.JSON200 == nil || rejection.JSON200.Status == nil || rejection.JSON200.Status.Rejection == nil {
			return fmt.Errorf("server did not record the rejection of enrollment request %q; the server may not support manual rejection", name)
		}
		return nil
	case kind == CertificateSigningRequestKind:
		getResponse, err = c.GetCertificateSigningRequestWithResponse(ctx, name)
		if err != nil {
			return fmt.Errorf("getting certificate signing request: %w", err)
		}
		if getResponse.HTTPResponse != nil {
			defer getResponse.HTTPResponse.Body.Close()
		}
		if getResponse.StatusCode() != http.StatusOK {
			return fmt.Errorf("getting certificate signing request: %d", getResponse.StatusCode())
		}
		if getResponse.JSON200 == nil {
			return fmt.Errorf("getting certificate signing request: empty response")
		}
		csr := getResponse.JSON200

		api.SetStatusCondition(&csr.Status.Conditions, api.Condition{
			Type:    api.ConditionTypeCertificateSigningRequestDenied,
			Status:  api.ConditionStatusTrue,
			Reason:  "Denied",
			Message: "Denied",
		})
		api.RemoveStatusCondition(&csr.Status.Conditions, api.ConditionTypeCertificateSigningRequestApproved)
		api.RemoveStatusCondition(&csr.Status.Conditions, api.ConditionTypeCertificateSigningRequestFailed)
		response, err = c.UpdateCertificateSigningRequestApproval(ctx, name, *csr)
	default:
		return fmt.Errorf("unsupported resource kind: %s", kind)
	}

	return processDenyReponse(response, err, kind, name)
}

func processDenyReponse(response interface{}, err error, kind ResourceKind, name string) error {
	errorPrefix := fmt.Sprintf("denying %s/%s", kind, name)
	if err != nil {
		return fmt.Errorf("%s: %w", errorPrefix, err)
	}

	v := reflect.ValueOf(response).Elem()
	if v.FieldByName("StatusCode").Int() != http.StatusOK {
		return fmt.Errorf(errorPrefix+": %d", v.FieldByName("StatusCode").Int())
	}

	return nil
}
