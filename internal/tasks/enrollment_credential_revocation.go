package tasks

import (
	"context"
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
	certificatesigningrequestservice "github.com/flightctl/flightctl/internal/service/certificatesigningrequest"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

func shouldProcessEnrollmentCredentialRevocation(event domain.Event) bool {
	return event.InvolvedObject.Kind == domain.CertificateSigningRequestKind &&
		event.Reason == domain.EventReasonEnrollmentCredentialRevoked
}

func processEnrollmentCredentialRevocation(ctx context.Context, orgId uuid.UUID, event domain.Event, deviceSvc deviceservice.Service, enrollmentRequestSvc enrollmentrequestservice.Service, csrSvc certificatesigningrequestservice.Service, log logrus.FieldLogger) error {
	ctx, cancel := context.WithTimeout(ctx, EnrollmentCredentialRevocationProcessingTimeout)
	defer cancel()

	credentialName := event.InvolvedObject.Name
	if credentialName == "" {
		return fmt.Errorf("enrollment credential revocation event is missing the credential name")
	}

	credential, status := csrSvc.GetCertificateSigningRequest(ctx, orgId, credentialName)
	if status.Code == http.StatusNotFound {
		log.Warnf("Skipping enrollment credential revocation consequences for %q: credential no longer exists", credentialName)
		return nil
	}
	if status.Code != http.StatusOK {
		return fmt.Errorf("get enrollment credential %q: %s", credentialName, status.Message)
	}
	if eventUID := event.InvolvedObject.Uid; credential != nil && eventUID != nil && *eventUID != lo.FromPtr(credential.Metadata.Uid) {
		log.Warnf("Skipping enrollment credential revocation consequences for %q: the credential was replaced", credentialName)
		return nil
	}
	if credential == nil || credential.Status == nil || !credential.Status.HasRevocation() {
		log.Infof("Skipping enrollment credential revocation consequences for %q: credential is not revoked", credentialName)
		return nil
	}

	credentialUID := domain.UIDOf(&credential.Metadata)
	if err := rejectPendingEnrollmentRequests(ctx, orgId, credentialUID, credentialName, enrollmentRequestSvc, log); err != nil {
		return fmt.Errorf("reject pending enrollment requests for credential %q: %w", credentialName, err)
	}
	if err := flagDevicesForRevokedCredential(ctx, orgId, credentialUID, credentialName, deviceSvc, log); err != nil {
		return fmt.Errorf("flag devices for revoked credential %q: %w", credentialName, err)
	}
	if _, status := csrSvc.MarkEnrollmentCredentialFlaggingCompleted(ctx, orgId, credentialName, credentialUID); status.Code != http.StatusOK {
		return fmt.Errorf("mark flagging completed for credential %q: %s", credentialName, status.Message)
	}
	return nil
}

func rejectPendingEnrollmentRequests(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, svc enrollmentrequestservice.Service, log logrus.FieldLogger) error {
	return updateInBatches(ctx, func(ctx context.Context) (int64, error) {
		count, status := svc.DenyEnrollmentRequestsForRevokedCredential(ctx, orgId, credentialUID, credentialName, domain.EnrollmentCredentialRevocationBatchSize)
		if status.Code != http.StatusOK {
			return 0, fmt.Errorf("deny enrollment requests: %s", status.Message)
		}
		if count > 0 {
			log.Infof("Denied %d pending enrollment request(s) for revoked enrollment credential %q", count, credentialName)
		}
		return count, nil
	})
}

func flagDevicesForRevokedCredential(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, svc deviceservice.Service, log logrus.FieldLogger) error {
	return updateInBatches(ctx, func(ctx context.Context) (int64, error) {
		count, status := svc.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credentialUID, domain.EnrollmentCredentialRevocationBatchSize)
		if status.Code != http.StatusOK {
			return 0, fmt.Errorf("flag devices: %s", status.Message)
		}
		if count > 0 {
			log.Infof("Flagged %d device(s) for revoked enrollment credential %q", count, credentialName)
		}
		return count, nil
	})
}

func updateInBatches(ctx context.Context, update func(context.Context) (int64, error)) error {
	for {
		count, err := update(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
	}
}
