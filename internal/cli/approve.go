package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type ApproveOptions struct {
	GlobalOptions

	ApproveLabels []string
	ReplaceLabels bool
}

func DefaultApproveOptions() *ApproveOptions {
	return &ApproveOptions{
		GlobalOptions: DefaultGlobalOptions(),
		ApproveLabels: []string{},
	}
}

func NewCmdApprove() *cobra.Command {
	o := DefaultApproveOptions()
	cmd := &cobra.Command{
		Use:   "approve TYPE/NAME or TYPE NAME",
		Short: "Approve a certificate signing or enrollment request.",
		Args:  cobra.RangeArgs(1, 2),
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

func (o *ApproveOptions) Bind(fs *pflag.FlagSet) {
	o.GlobalOptions.Bind(fs)

	fs.StringArrayVarP(&o.ApproveLabels, "label", "l", []string{}, "Labels to set on the device, as a comma-separated list of key=value.")
	fs.BoolVar(&o.ReplaceLabels, "replace-labels", false, "Use labels as the complete final set, don't merge with agent-provided labels.")
}

func (o *ApproveOptions) Complete(cmd *cobra.Command, args []string) error {
	if err := o.GlobalOptions.Complete(cmd, args); err != nil {
		return err
	}

	return nil
}

func (o *ApproveOptions) Validate(args []string) error {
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
		return fmt.Errorf("specify a specific request resource to approve")
	}

	if len(o.ApproveLabels) > 0 && kind != EnrollmentRequestKind {
		return fmt.Errorf("labels only apply to %s approval", EnrollmentRequestKind)
	}

	if o.ReplaceLabels && kind != EnrollmentRequestKind {
		return fmt.Errorf("--replace-labels only applies to %s approval", EnrollmentRequestKind)
	}

	return nil
}

func (o *ApproveOptions) Run(ctx context.Context, args []string) error {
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

	var response *http.Response
	var getResponse *apiclient.GetCertificateSigningRequestResponse

	switch {
	case kind == EnrollmentRequestKind:
		labels := util.LabelArrayToMap(o.ApproveLabels)
		approval := api.EnrollmentRequestApproval{
			Approved:      true,
			Labels:        &labels,
			ReplaceLabels: &o.ReplaceLabels,
		}
		// Approving a manually rejected request is an explicit override that must
		// match the version the caller observed. Read the current version so the
		// server rejects the override if the request changes after this command
		// reads it.
		getResponse, getErr := c.GetEnrollmentRequestWithResponse(ctx, name)
		if getErr != nil {
			return fmt.Errorf("getting enrollment request: %w", getErr)
		}
		if getResponse.StatusCode() != http.StatusOK {
			return &CLIError{Context: fmt.Sprintf("getting enrollment request %q", name), Err: &APIError{Status: ParseStatusFromBody(getResponse.Body)}}
		}
		if getResponse.JSON200 == nil {
			return fmt.Errorf("getting enrollment request: empty response")
		}
		if getResponse.JSON200.Status != nil && getResponse.JSON200.Status.Rejection != nil {
			approval.ResourceVersion = getResponse.JSON200.Metadata.ResourceVersion
		}
		response, err = c.ApproveEnrollmentRequest(ctx, name, approval)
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
			Type:    api.ConditionTypeCertificateSigningRequestApproved,
			Status:  api.ConditionStatusTrue,
			Reason:  "Approved",
			Message: "Approved",
		})
		api.RemoveStatusCondition(&csr.Status.Conditions, api.ConditionTypeCertificateSigningRequestDenied)
		api.RemoveStatusCondition(&csr.Status.Conditions, api.ConditionTypeCertificateSigningRequestFailed)
		response, err = c.UpdateCertificateSigningRequestApproval(ctx, name, *csr)
	default:
		return fmt.Errorf("unsupported resource kind: %s", kind)
	}

	return processApprovalResponse(response, err, "approving", kind, name)
}

func processApprovalResponse(response *http.Response, err error, action string, kind ResourceKind, name string) error {
	errorPrefix := fmt.Sprintf("%s %s/%s", action, kind, name)
	if err != nil {
		return fmt.Errorf("%s: %w", errorPrefix, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var responseError api.Status
		// not handling errors as we are only interested in the message
		// and in case there will be a problem in reading the body or unmarshalling it
		// we will print the status like
		// Error: approving enrollmentrequest/<name>:  (422 Unprocessable Entity)
		body, _ := io.ReadAll(response.Body)
		_ = json.Unmarshal(body, &responseError)

		return fmt.Errorf("%s: %s (%s)", errorPrefix, responseError.Message, response.Status)
	}

	return nil
}
