package reporter

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	flightctlcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/version"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"
)

type terminalChannelError struct {
	err error
}

func (e *terminalChannelError) Error() string { return e.err.Error() }
func (e *terminalChannelError) Unwrap() error { return e.err }

var (
	errHandshakeTimeout = errors.New("timed out waiting for parent welcome")
	errSendTimeout      = status.Error(codes.DeadlineExceeded, "timed out sending channel message")
)

type channelMessageResult struct {
	msg *instancev1.InstanceChannelMessage
	err error
}

func (r *Reporter) run(ctx context.Context) error {
	if !r.cfg.Enabled {
		err := r.retryStoreOperation(ctx, "persist disabled instance state", func() error {
			return r.writeNotConfigured(ctx)
		})
		if ctx.Err() != nil {
			// The operation error is the expected context error during shutdown.
			return nil
		}
		return err
	}
	if err := r.ensureLoadableConfig(ctx); err != nil {
		if ctx.Err() != nil {
			// The operation error is the expected context error during shutdown.
			return nil
		}
		return err
	}

	identity, err := r.ensureIdentityWithRetry(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The operation error is the expected context error during shutdown.
			return nil
		}
		return err
	}
	if len(identity.Certificate) == 0 {
		if len(r.cfg.BootstrapCertificate.Certificate) == 0 {
			err := fmt.Errorf("instance is not approved and no bootstrap certificate is configured")
			r.recordError(ctx, "BootstrapMissing", err)
			return err
		}
		resp, err := r.WaitForApproval(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if resp.GetState() == instancev1.RegistrationState_REGISTRATION_STATE_REJECTED {
			return nil
		}
		identity, err = r.getIdentityWithRetry(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if identity == nil || len(identity.Certificate) == 0 {
			err := fmt.Errorf("approved instance has no certificate")
			r.recordError(ctx, "CertificateMissing", err)
			return err
		}
	}

	if err := r.ensureConfiguredStateWithRetry(ctx, identity); err != nil {
		if ctx.Err() != nil {
			// The operation error is the expected context error during shutdown.
			return nil
		}
		return err
	}
	r.instanceID = identity.InstanceID.String()
	return r.runChannelWithReconnect(ctx, identity)
}

func (r *Reporter) writeNotConfigured(ctx context.Context) error {
	state, err := r.deps.Store.GetExportState(ctx)
	if err != nil {
		return err
	}
	if state == nil {
		state = &model.InstanceExportState{ID: model.InstanceExportStateRowID}
	}
	state.Configured = false
	state.State = domain.ParentConnectionStateNotConfigured
	state.DisplayName = ""
	state.ParentURL = ""
	state.ReportIntervalSeconds = 0
	state.LastReportTime = nil
	state.LastErrorTime = nil
	state.LastErrorReason = ""
	state.LastErrorMessage = ""
	state.CertificateExpirationTime = nil
	state.Organizations.Data = nil
	state.RefusedItemCount = 0
	state.RefusedItems.Data = nil
	return r.deps.Store.SaveExportState(ctx, state)
}

func (r *Reporter) ensureLoadableConfig(ctx context.Context) error {
	if r.cfg.Source == nil {
		return nil
	}
	for attempt := 1; ; attempt++ {
		cfg, err := LoadConfig(*r.cfg.Source)
		if err == nil {
			cfg.Source = r.cfg.Source
			cfg.ApprovalPoll = r.cfg.ApprovalPoll
			cfg.ReportPoll = r.cfg.ReportPoll
			r.cfg = cfg
			return nil
		}
		r.markDisconnected(ctx)
		r.recordError(ctx, "ConfigurationError", err)
		if waitErr := r.wait(ctx, r.reportDelay(attempt)); waitErr != nil {
			return waitErr
		}
	}
}

func (r *Reporter) ensureConfiguredState(ctx context.Context, identity *model.InstanceIdentity) error {
	state, err := r.loadState(ctx, identity)
	if err != nil {
		return err
	}
	state.Configured = true
	state.DisplayName = r.cfg.DisplayName
	state.ParentURL = r.cfg.ParentURL
	state.ReportIntervalSeconds = int(durationSeconds(r.cfg.ReportInterval))
	if certificate, err := flightctlcrypto.ParsePEMCertificate(identity.Certificate); err != nil {
		r.deps.Log.WithError(err).Warn("Failed to parse instance certificate while updating connection state")
	} else {
		state.CertificateExpirationTime = &certificate.NotAfter
	}
	switch state.State {
	case "", domain.ParentConnectionStateNotConfigured, domain.ParentConnectionStatePending, domain.ParentConnectionStateRejected:
		state.State = domain.ParentConnectionStateDisconnected
	}
	return r.deps.Store.SaveExportState(ctx, state)
}

func (r *Reporter) runChannelWithReconnect(ctx context.Context, identity *model.InstanceIdentity) error {
	attempt := 1
	for {
		if ctx.Err() != nil {
			return nil
		}
		connected, err := r.runChannel(ctx, identity)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			// The channel error is the expected context error during shutdown.
			return nil
		}
		var terminal *terminalChannelError
		if errors.Is(err, ErrUnsupportedVersion) || errors.As(err, &terminal) {
			return err
		}
		switch status.Code(err) {
		case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument:
			return err
		}
		if connected {
			attempt = 1
		}
		delay := r.reportDelay(attempt)
		attempt++
		if waitErr := r.wait(ctx, delay); waitErr != nil {
			// wait only returns the context error, which is a clean shutdown.
			return nil
		}
		latest, loadErr := r.deps.Store.GetIdentity(ctx)
		if loadErr != nil {
			r.deps.Log.WithError(loadErr).Warn("Failed to refresh instance identity; using the last known identity")
		} else if latest != nil {
			identity = latest
		}
	}
}

func (r *Reporter) runChannel(ctx context.Context, identity *model.InstanceIdentity) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	client, stream, organizations, err := r.openChannel(ctx, streamCtx, streamCancel, identity)
	if err != nil {
		return false, err
	}
	defer r.closeClient(client)
	defer r.closeSend(stream)

	return r.runHeartbeatLoop(ctx, streamCancel, stream, identity, organizations)
}

func (r *Reporter) openChannel(ctx, streamCtx context.Context, streamCancel context.CancelFunc, identity *model.InstanceIdentity) (Client, instancev1.InstanceService_InstanceChannelClient, []*instancev1.ProposedOrganization, error) {
	cert, err := tls.X509KeyPair(identity.Certificate, []byte(identity.PrivateKey))
	if err != nil {
		err := fmt.Errorf("load instance certificate: %w", err)
		r.markDisconnected(ctx)
		r.recordError(ctx, "CertificateInvalid", err)
		return nil, nil, nil, &terminalChannelError{err: err}
	}
	leaf, err := flightctlcrypto.ParsePEMCertificate(identity.Certificate)
	if err != nil {
		r.markDisconnected(ctx)
		r.recordError(ctx, "CertificateInvalid", err)
		return nil, nil, nil, &terminalChannelError{err: err}
	}
	now := r.deps.Clock.Now()
	if now.After(leaf.NotAfter) {
		err := fmt.Errorf("instance certificate expired at %s", leaf.NotAfter.Format(time.RFC3339))
		r.markDisconnected(ctx)
		r.recordError(ctx, "CertificateExpired", err)
		return nil, nil, nil, &terminalChannelError{err: err}
	}
	if now.Before(leaf.NotBefore) {
		err := fmt.Errorf("instance certificate is not valid before %s", leaf.NotBefore.Format(time.RFC3339))
		r.markDisconnected(ctx)
		r.recordError(ctx, "CertificateNotYetValid", err)
		return nil, nil, nil, err
	}

	client, err := r.deps.Clients.NewClient(r.cfg.ParentURL, r.cfg.CABundle, cert)
	if err != nil {
		r.markDisconnected(ctx)
		r.recordError(ctx, "ClientConfiguration", err)
		return nil, nil, nil, &terminalChannelError{err: err}
	}

	stream, err := client.OpenChannel(streamCtx)
	if err != nil {
		r.closeClient(client)
		r.markDisconnected(ctx)
		return nil, nil, nil, r.recordRPCError(ctx, err)
	}

	organizations, err := r.proposedOrganizations(ctx)
	if err != nil {
		r.closeClient(client)
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		r.markDisconnected(ctx)
		r.recordError(ctx, "OrganizationsUnavailable", err)
		return nil, nil, nil, err
	}

	hello := &instancev1.Hello{
		InstanceId:     identity.InstanceID.String(),
		ProductVersion: version.Get().String(),
		CadenceSeconds: durationSeconds(r.cfg.ReportInterval),
		Features:       []string{},
		Organizations:  &instancev1.OrganizationList{Organizations: organizations},
		InstancesBelow: &instancev1.InstanceList{},
		LastReportId:   "",
	}
	if err := r.sendChannelMessage(ctx, streamCancel, stream, &instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: hello},
	}); err != nil {
		// When the parent rejects the stream before reading Hello, Send can
		// return io.EOF. Recv then returns the actual RPC status, which is
		// needed to distinguish terminal rejections from retryable failures.
		if errors.Is(err, io.EOF) {
			if _, recvErr := stream.Recv(); recvErr != nil {
				err = recvErr
			}
		}
		r.closeClient(client)
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		r.markDisconnected(ctx)
		return nil, nil, nil, r.recordRPCError(ctx, err)
	}

	msg, err := r.receiveHandshake(ctx, stream)
	if err != nil {
		r.closeClient(client)
		r.markDisconnected(ctx)
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		if errors.Is(err, errHandshakeTimeout) {
			r.recordError(ctx, "HandshakeTimeout", err)
			return nil, nil, nil, err
		}
		return nil, nil, nil, r.recordRPCError(ctx, err)
	}

	var welcome *instancev1.Welcome
	switch payload := msg.GetPayload().(type) {
	case *instancev1.InstanceChannelMessage_Welcome:
		welcome = payload.Welcome
	case *instancev1.InstanceChannelMessage_Error:
		channelErr := payload.Error
		err := fmt.Errorf("parent error %s: %s", channelErr.GetCode(), channelErr.GetMessage())
		r.closeClient(client)
		r.markDisconnected(ctx)
		r.recordError(ctx, channelErr.GetCode(), err)
		if channelErr.GetRetryable() {
			return nil, nil, nil, err
		}
		return nil, nil, nil, &terminalChannelError{err: err}
	default:
		err := fmt.Errorf("expected welcome from parent, got %T", msg.GetPayload())
		r.closeClient(client)
		r.markDisconnected(ctx)
		r.recordError(ctx, "ProtocolError", err)
		return nil, nil, nil, &terminalChannelError{err: err}
	}
	if err := r.applyGrants(ctx, identity, organizations, welcome.GetGrants()); err != nil {
		r.closeClient(client)
		return nil, nil, nil, err
	}
	return client, stream, organizations, nil
}

func (r *Reporter) runHeartbeatLoop(ctx context.Context, streamCancel context.CancelFunc, stream instancev1.InstanceService_InstanceChannelClient, identity *model.InstanceIdentity, organizations []*instancev1.ProposedOrganization) (bool, error) {
	incoming := make(chan *instancev1.InstanceChannelMessage, 1)
	errCh := make(chan error, 1)
	go r.readChannel(ctx, stream, incoming, errCh)

	stable := false
	var inFlight *pendingReport

	// The first report after the handshake carries any changes that
	// accumulated while disconnected. With no changes it is the heartbeat.
	report, err := r.sendScheduledReport(ctx, streamCancel, stream)
	if err != nil {
		if ctx.Err() != nil {
			return stable, nil
		}
		r.markDisconnected(ctx)
		return stable, r.recordRPCError(ctx, err)
	}
	inFlight = report

	timer := r.deps.Clock.NewTimer(r.cfg.ReportInterval)
	defer timer.Stop()
	ackTimeout := r.responseTimeout()
	ackTimer := r.deps.Clock.NewTimer(ackTimeout)
	stopTimer(ackTimer)
	defer ackTimer.Stop()
	resetTimer(ackTimer, ackTimeout)
	ackC := ackTimer.C()

	for {
		select {
		case <-ctx.Done():
			return stable, nil
		case err := <-errCh:
			if ctx.Err() != nil {
				// The receive error is the expected context error during shutdown.
				return stable, nil
			}
			r.markDisconnected(ctx)
			return stable, r.recordRPCError(ctx, err)
		case <-ackC:
			if ctx.Err() != nil {
				return stable, nil
			}
			err := fmt.Errorf("report acknowledgement timed out")
			r.markDisconnected(ctx)
			r.recordError(ctx, "ReportAckTimeout", err)
			return stable, err
		case <-r.grantChanged:
			if inFlight != nil {
				// The acknowledgement path re-reads grants and dirty rows.
				continue
			}
			report, err := r.sendDirtyReport(ctx, streamCancel, stream)
			if err != nil {
				if ctx.Err() != nil {
					return stable, nil
				}
				r.markDisconnected(ctx)
				return stable, r.recordRPCError(ctx, err)
			}
			if report == nil {
				resetTimer(timer, r.cfg.ReportInterval)
				continue
			}
			inFlight = report
			resetTimer(ackTimer, ackTimeout)
			ackC = ackTimer.C()
		case msg := <-incoming:
			if ctx.Err() != nil {
				return stable, nil
			}
			acked, err := r.handleChannelMessage(ctx, identity, organizations, msg, inFlight)
			if err != nil {
				r.markDisconnected(ctx)
				return stable, err
			}
			if !acked {
				continue
			}
			stable = true
			inFlight = nil
			stopTimer(ackTimer)
			ackC = nil

			// A change made while the report was in flight remains dirty.
			// Send it now rather than waiting for the next cadence.
			report, err := r.sendDirtyReport(ctx, streamCancel, stream)
			if err != nil {
				if ctx.Err() != nil {
					return stable, nil
				}
				r.markDisconnected(ctx)
				return stable, r.recordRPCError(ctx, err)
			}
			if report != nil {
				inFlight = report
				resetTimer(ackTimer, ackTimeout)
				ackC = ackTimer.C()
			}
			resetTimer(timer, r.cfg.ReportInterval)
		case <-timer.C():
			if ctx.Err() != nil {
				return stable, nil
			}
			if inFlight == nil {
				report, err := r.sendScheduledReport(ctx, streamCancel, stream)
				if err != nil {
					if ctx.Err() != nil {
						return stable, nil
					}
					r.markDisconnected(ctx)
					return stable, r.recordRPCError(ctx, err)
				}
				inFlight = report
				resetTimer(ackTimer, ackTimeout)
				ackC = ackTimer.C()
			}
			resetTimer(timer, r.cfg.ReportInterval)
		}
	}
}

func (r *Reporter) sendDirtyReport(ctx context.Context, streamCancel context.CancelFunc, stream instancev1.InstanceService_InstanceChannelClient) (*pendingReport, error) {
	report, err := r.buildDeviceReport(ctx, r.deps.Clock.Now())
	if err != nil || report == nil {
		return report, err
	}
	if err := r.sendReport(ctx, streamCancel, stream, report); err != nil {
		return nil, err
	}
	return report, nil
}

func (r *Reporter) sendScheduledReport(ctx context.Context, streamCancel context.CancelFunc, stream instancev1.InstanceService_InstanceChannelClient) (*pendingReport, error) {
	report, err := r.sendDirtyReport(ctx, streamCancel, stream)
	if err != nil {
		return nil, err
	}
	if report != nil {
		return report, nil
	}
	heartbeat := r.newHeartbeat()
	if err := r.sendReport(ctx, streamCancel, stream, heartbeat); err != nil {
		return nil, err
	}
	return heartbeat, nil
}

func (r *Reporter) sendReport(ctx context.Context, streamCancel context.CancelFunc, stream instancev1.InstanceService_InstanceChannelClient, report *pendingReport) error {
	if report == nil || report.proto == nil {
		return fmt.Errorf("report payload is required")
	}
	return r.sendChannelMessage(ctx, streamCancel, stream, &instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Report{Report: report.proto},
	})
}

func (r *Reporter) readChannel(ctx context.Context, stream instancev1.InstanceService_InstanceChannelClient, incoming chan<- *instancev1.InstanceChannelMessage, errCh chan<- error) {
	for {
		msg, err := stream.Recv()
		if err != nil {
			if ctx.Err() != nil {
				// Recv returns the expected context error during shutdown.
				return
			}
			select {
			case errCh <- err:
			case <-ctx.Done():
			}
			return
		}
		select {
		case incoming <- msg:
		case <-ctx.Done():
			return
		}
	}
}

func (r *Reporter) sendChannelMessage(ctx context.Context, streamCancel context.CancelFunc, stream instancev1.InstanceService_InstanceChannelClient, msg *instancev1.InstanceChannelMessage) error {
	// Cancel the stream if the send exceeds its bound. Send is synchronous so
	// message ordering and timing stay unchanged in the common case.
	timer := time.AfterFunc(r.responseTimeout(), streamCancel)
	defer timer.Stop()
	stopCancel := context.AfterFunc(ctx, streamCancel)
	defer stopCancel()

	err := stream.Send(msg)
	if !timer.Stop() {
		return errSendTimeout
	}
	return err
}

func (r *Reporter) closeSend(stream instancev1.InstanceService_InstanceChannelClient) {
	if err := stream.CloseSend(); err != nil {
		r.deps.Log.WithError(err).Debug("Failed to close instance channel send stream")
	}
}

func (r *Reporter) handleChannelMessage(ctx context.Context, identity *model.InstanceIdentity, organizations []*instancev1.ProposedOrganization, msg *instancev1.InstanceChannelMessage, inFlight *pendingReport) (bool, error) {
	switch payload := msg.GetPayload().(type) {
	case *instancev1.InstanceChannelMessage_Welcome:
		return false, r.applyGrants(ctx, identity, organizations, payload.Welcome.GetGrants())
	case *instancev1.InstanceChannelMessage_GrantSet:
		return false, r.applyGrants(ctx, identity, organizations, payload.GrantSet)
	case *instancev1.InstanceChannelMessage_ReportAck:
		ack := payload.ReportAck
		if inFlight == nil || ack.GetReportId() != inFlight.id {
			err := fmt.Errorf("unexpected report acknowledgement %q", ack.GetReportId())
			r.recordError(ctx, "ProtocolError", err)
			return false, &terminalChannelError{err: err}
		}
		if err := r.applyReportAck(ctx, inFlight, ack, r.deps.Clock.Now()); err != nil {
			return false, err
		}
		return true, r.markConnected(ctx, identity)
	case *instancev1.InstanceChannelMessage_Error:
		channelErr := payload.Error
		err := fmt.Errorf("parent error %s: %s", channelErr.GetCode(), channelErr.GetMessage())
		r.recordError(ctx, channelErr.GetCode(), err)
		if channelErr.GetRetryable() {
			return false, err
		}
		return false, &terminalChannelError{err: err}
	case *instancev1.InstanceChannelMessage_Command,
		*instancev1.InstanceChannelMessage_RenewalResponse:
		return false, nil
	default:
		err := fmt.Errorf("unexpected message from parent: %T", payload)
		r.recordError(ctx, "ProtocolError", err)
		return false, &terminalChannelError{err: err}
	}
}

func (r *Reporter) applyGrants(ctx context.Context, identity *model.InstanceIdentity, organizations []*instancev1.ProposedOrganization, grants *instancev1.GrantSet) error {
	r.setGrants(grants)
	statuses := make([]domain.ParentConnectionOrganization, 0, len(organizations))
	for _, organization := range organizations {
		status := "NotAccepted"
		if grants != nil {
			for _, grant := range grants.GetGrants() {
				if grant.GetChildOrgId() == organization.GetId() {
					status = "Reported"
					break
				}
			}
		}
		statuses = append(statuses, domain.ParentConnectionOrganization{
			ID:          organization.GetId(),
			DisplayName: organization.GetDisplayName(),
			Status:      status,
		})
	}
	state, err := r.loadState(ctx, identity)
	if err != nil {
		return err
	}
	state.Organizations = model.JSONField[[]domain.ParentConnectionOrganization]{Data: statuses}
	return r.deps.Store.SaveExportState(ctx, state)
}

func (r *Reporter) markConnected(ctx context.Context, identity *model.InstanceIdentity) error {
	state, err := r.loadState(ctx, identity)
	if err != nil {
		return err
	}
	now := r.deps.Clock.Now()
	state.Configured = true
	state.State = domain.ParentConnectionStateConnected
	state.LastReportTime = &now
	state.LastErrorTime = nil
	state.LastErrorReason = ""
	state.LastErrorMessage = ""
	r.applyRefusalState(state)
	return r.deps.Store.SaveExportState(ctx, state)
}

func (r *Reporter) markDisconnected(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	state, err := r.deps.Store.GetExportState(ctx)
	if err != nil {
		r.deps.Log.WithError(err).Error("failed to load instance state while marking disconnected")
		return
	}
	if state == nil {
		state = &model.InstanceExportState{ID: model.InstanceExportStateRowID}
	}
	state.Configured = true
	state.State = domain.ParentConnectionStateDisconnected
	if err := r.deps.Store.SaveExportState(ctx, state); err != nil {
		r.deps.Log.WithError(err).Error("failed to persist disconnected state")
	}
}

func (r *Reporter) receiveHandshake(ctx context.Context, stream instancev1.InstanceService_InstanceChannelClient) (*instancev1.InstanceChannelMessage, error) {
	resultCh := make(chan channelMessageResult, 1)
	go func() {
		msg, err := stream.Recv()
		resultCh <- channelMessageResult{msg: msg, err: err}
	}()
	timer := r.deps.Clock.NewTimer(r.responseTimeout())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C():
		return nil, errHandshakeTimeout
	case result := <-resultCh:
		return result.msg, result.err
	}
}

func (r *Reporter) responseTimeout() time.Duration {
	timeout := 3 * r.cfg.ReportInterval
	if timeout < time.Second {
		timeout = time.Second
	}
	if timeout > time.Minute {
		timeout = time.Minute
	}
	return timeout
}

func (r *Reporter) reportDelay(attempt int) time.Duration {
	delay := poll.CalculateBackoffDelay(&r.cfg.ReportPoll, attempt)
	if r.cfg.ReportPoll.MaxDelay > 0 && delay > r.cfg.ReportPoll.MaxDelay {
		return r.cfg.ReportPoll.MaxDelay
	}
	return delay
}

func resetTimer(timer clock.Timer, duration time.Duration) {
	stopTimer(timer)
	timer.Reset(duration)
}

func stopTimer(timer clock.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C():
		default:
		}
	}
}
