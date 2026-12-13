package agentserver

import (
	stderrors "errors"
	"io"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/logsession"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LogSessions returns the registry of pending log sessions this instance is
// waiting on. A session is answered by the instance that created it, which is
// the same rendezvous the console uses.
func (s *AgentGrpcServer) LogSessions() *logsession.Registry {
	return s.logSessions
}

// Serve answers one log session.
//
// The agent opens the stream and names the session; the service decides who
// the agent is from the verified client certificate of the connection and
// refuses any session that belongs to another device or organization. Only
// after that binding does the query leave the service.
func (s *AgentGrpcServer) Serve(stream pb.DeviceLogsService_ServeServer) error {
	ctx := stream.Context()

	first, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "the log stream carried no attach message: %v", err)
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

	session, err := s.logSessions.Claim(attach.GetSessionId(), orgID, deviceName)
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
	defer s.logSessions.Close(session)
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

func (s *AgentGrpcServer) pumpLogRecords(stream pb.DeviceLogsService_ServeServer, session *logsession.Session) error {
	ctx := stream.Context()

	for {
		message, err := stream.Recv()
		if err != nil {
			if stderrors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		var record logsession.Record
		switch {
		case message.GetContent() != nil:
			payload, err := devicelogs.DecodeResponse(message.GetContent())
			if err != nil {
				s.log.Warnf("device %s sent undecodable log content for session %s: %v",
					session.DeviceName, session.ID, err)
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

		select {
		case session.Records <- record:
		case <-session.Done():
			// The caller has gone. Ending the stream is what stops the device
			// assembling a response nobody will read.
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}

		if record.Terminal() {
			return nil
		}
	}
}
