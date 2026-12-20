package agentserver

import (
	"context"
	stderrors "errors"
	"io"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/crypto/signer"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/logsession"
	"github.com/flightctl/flightctl/internal/org"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// defaultLogAttachTimeout bounds how long a stream may stay open without
// naming a session. It applies to the attach only: once a session is claimed a
// followed log may stay open as long as it likes, even with nothing to send.
const defaultLogAttachTimeout = 30 * time.Second

// DeviceLogsHandler serves the device log RPC. It is independent of the
// console router: a caller authorized for logs is not thereby authorized for
// a shell, and the two share no session state.
type DeviceLogsHandler struct {
	pb.UnimplementedDeviceLogsServiceServer
	log      logrus.FieldLogger
	ca       *crypto.CAClient
	sessions *logsession.Registry
	// logAttachTimeout overrides defaultLogAttachTimeout when non-zero.
	logAttachTimeout time.Duration
}

// NewDeviceLogsHandler returns a handler over the given pending sessions.
func NewDeviceLogsHandler(log logrus.FieldLogger, ca *crypto.CAClient, sessions *logsession.Registry) *DeviceLogsHandler {
	return &DeviceLogsHandler{log: log, ca: ca, sessions: sessions}
}

// Sessions returns the registry of pending log sessions this handler is
// waiting on. A session is answered by the instance that created it, which is
// the same rendezvous the console uses.
func (s *DeviceLogsHandler) Sessions() *logsession.Registry { return s.sessions }

// LogSessions returns the registry of pending log sessions this server is
// waiting on.
func (s *AgentGrpcServer) LogSessions() *logsession.Registry {
	if s.deviceLogs == nil {
		return nil
	}
	return s.deviceLogs.Sessions()
}

// identityFromPeer names the device on the other end of the connection. It
// repeats the console server's derivation rather than sharing it, because the
// log handler must keep working if the console router is removed.
func (s *DeviceLogsHandler) identityFromPeer(ctx context.Context) (string, uuid.UUID, error) {
	cert, err := verifiedPeerCertificate(ctx)
	if err != nil {
		return "", uuid.Nil, err
	}
	if s.ca == nil || s.ca.Cfg == nil {
		return "", uuid.Nil, status.Error(codes.Internal, "CA not configured")
	}
	fingerprint, err := signer.DeviceFingerprintFromCN(s.ca.Cfg, cert.Subject.CommonName)
	if err != nil {
		return "", uuid.Nil, status.Errorf(codes.Unauthenticated, "invalid client certificate: %v", err)
	}
	orgID, present, err := signer.GetOrgIDExtensionFromCert(cert)
	if err != nil {
		return "", uuid.Nil, status.Errorf(codes.Unauthenticated, "failed to extract organization ID: %v", err)
	}
	if !present {
		orgID = org.DefaultID
	}
	return fingerprint, orgID, nil
}

// Serve answers one log session.
//
// The agent opens the stream and names the session; the service decides who
// the agent is from the verified client certificate of the connection and
// refuses any session that belongs to another device or organization. Only
// after that binding does the query leave the service.
func (s *DeviceLogsHandler) Serve(stream pb.DeviceLogsService_ServeServer) error {
	ctx := stream.Context()

	first, err := s.recvAttach(stream)
	if err != nil {
		return err
	}
	attach := first.GetAttach()
	if attach == nil {
		return status.Error(codes.InvalidArgument, "the first message of a log stream must be an attach")
	}
	if attach.GetSessionId() == "" {
		return status.Error(codes.InvalidArgument, "the attach message names no session")
	}

	deviceName, orgID, err := s.identityFromPeer(ctx)
	if err != nil {
		return err
	}

	session, err := s.sessions.Claim(attach.GetSessionId(), orgID, deviceName)
	if err != nil {
		switch {
		case stderrors.Is(err, logsession.ErrSessionNotOwned):
			return status.Error(codes.PermissionDenied, "the log session belongs to another device")
		case stderrors.Is(err, logsession.ErrSessionNotFound):
			return status.Error(codes.NotFound, "no pending log session with that identifier")
		default:
			return status.Error(codes.Internal, "the log session could not be claimed")
		}
	}
	// Claiming consumes the session. Closing it here releases the caller's
	// reader on every exit path, including a device that disconnects without
	// sending a result.
	defer s.sessions.Close(session)
	// The claim made this the only writer, so this is the only close. It runs
	// on every path after the claim, including a failure to hand over the
	// query: a reader that is waiting for the first message learns at once
	// that none is coming instead of waiting out its whole budget.
	defer close(session.Records)

	if err := stream.Send(&pb.DeviceLogsQuery{Request: session.Request}); err != nil {
		return err
	}

	return s.pumpLogRecords(stream, session)
}

// recvAttach reads the opening message under the attach timeout. No session
// has been claimed yet, so session expiry does not bound this read and a
// connection that never speaks would otherwise hold the handler indefinitely.
// Returning from the handler tears the stream down, which releases the
// goroutine left in Recv.
func (s *DeviceLogsHandler) recvAttach(stream pb.DeviceLogsService_ServeServer) (*pb.DeviceLogsMessage, error) {
	timeout := s.logAttachTimeout
	if timeout <= 0 {
		timeout = defaultLogAttachTimeout
	}
	// Buffered so the goroutine can finish after the handler has given up.
	received := make(chan receivedLogMessage, 1)
	go func() {
		message, err := stream.Recv()
		received <- receivedLogMessage{message: message, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case next := <-received:
		if next.err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "the log stream carried no attach message: %v", next.err)
		}
		return next.message, nil
	case <-timer.C:
		return nil, status.Error(codes.DeadlineExceeded, "the log stream did not attach in time")
	case <-stream.Context().Done():
		return nil, stream.Context().Err()
	}
}

// receivedLogMessage is one outcome of a read from the device's stream.
type receivedLogMessage struct {
	message *pb.DeviceLogsMessage
	err     error
}

// readLogStream is the stream's only reader. It exists because stream.Recv
// blocks until the device sends something and a followed log that has gone
// quiet sends nothing: reading from here is what lets the handler notice a
// released session straight away instead of waiting out the next record.
// Returning from the handler is in turn what releases this goroutine, since
// that is when gRPC tears the stream down. The same arrangement carries the
// console streams; see forwardChannels.
//
// The channel holds one message, so the device may run exactly one read ahead
// of the handler and no further.
func readLogStream(stream pb.DeviceLogsService_ServeServer, received chan<- receivedLogMessage, stop <-chan struct{}) {
	for {
		message, err := stream.Recv()
		select {
		case received <- receivedLogMessage{message: message, err: err}:
		case <-stop:
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *DeviceLogsHandler) pumpLogRecords(stream pb.DeviceLogsService_ServeServer, session *logsession.Session) error {
	ctx := stream.Context()

	received := make(chan receivedLogMessage, 1)
	stop := make(chan struct{})
	defer close(stop)
	go readLogStream(stream, received, stop)

	for {
		var next receivedLogMessage
		select {
		case next = <-received:
		case <-session.Done():
			// The caller has gone. Ending the stream is what stops the device
			// assembling a response nobody will read, and it is reached here
			// whether or not the device had a further record to send.
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}

		if next.err != nil {
			if stderrors.Is(next.err, io.EOF) {
				return nil
			}
			return next.err
		}
		message := next.message

		var record logsession.Record
		switch {
		case message.GetContent() != nil:
			payload, err := devicelogs.DecodeResponse(message.GetContent())
			if err != nil {
				// The session identifier is left out deliberately. It is not
				// on its own enough to reach a stream, since a session is
				// handed over only to the device the connection authenticated
				// as, but it is single-use and names a caller's request, so it
				// does not belong in a log either. The decode error is one of
				// this service's own fixed messages, so it carries neither an
				// identifier nor any of the device's log content.
				s.log.Warnf("device %s sent undecodable log content: %v", session.DeviceName, err)
				return status.Error(codes.InvalidArgument, "the log content could not be decoded")
			}
			record.Payload = &payload
		case message.GetResult() != nil:
			record.Result = &logsession.Result{
				Code:    devicelogs.DecodeResultCode(message.GetResult().GetCode()),
				Message: message.GetResult().GetMessage(),
			}
		case message.GetAttach() != nil:
			return status.Error(codes.InvalidArgument, "a log stream may only attach once")
		default:
			return status.Error(codes.InvalidArgument, "the log stream carried an empty message")
		}

		// Handing the record over blocks while the caller is behind, which is
		// the backpressure that keeps a record from being dropped.
		select {
		case session.Records <- record:
		case <-session.Done():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}

		if record.Terminal() {
			return nil
		}
	}
}
