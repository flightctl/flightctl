package agentserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"sync"
	"testing"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	cacfg "github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/logsession"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const testDeviceFingerprint = "abcdef0123456789abcdef0123456789"

// scriptedLogStream plays a fixed sequence of agent messages and records what
// the service sent back.
type scriptedLogStream struct {
	grpc.ServerStream
	ctx      context.Context
	incoming []*pb.DeviceLogsMessage
	recvErr  error
	sendErr  error
	// endless keeps producing content after the script, the way a followed
	// log does, so the handler's exit is decided by the caller and not by the
	// fixture running out.
	endless bool
	sent    []*pb.DeviceLogsQuery
}

func (s *scriptedLogStream) Context() context.Context { return s.ctx }

func (s *scriptedLogStream) Send(query *pb.DeviceLogsQuery) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, query)
	return nil
}

func (s *scriptedLogStream) Recv() (*pb.DeviceLogsMessage, error) {
	if len(s.incoming) == 0 {
		if s.recvErr != nil {
			return nil, s.recvErr
		}
		if s.endless {
			return content("line\n"), nil
		}
		return nil, io.EOF
	}
	next := s.incoming[0]
	s.incoming = s.incoming[1:]
	return next, nil
}

// quietLogStream plays its script and then goes quiet, the way a followed log
// with nothing new to report does: the read blocks instead of returning, so
// the handler's exit has to come from somewhere other than the next record.
type quietLogStream struct {
	grpc.ServerStream
	ctx      context.Context
	incoming []*pb.DeviceLogsMessage
	// quiet is closed once the script is exhausted, so a test can wait for
	// the handler to be parked in a read rather than guess at it.
	quiet       chan struct{}
	quietOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once
	sent        []*pb.DeviceLogsQuery
}

func newQuietLogStream(ctx context.Context, script ...*pb.DeviceLogsMessage) *quietLogStream {
	return &quietLogStream{
		ctx:      ctx,
		incoming: script,
		quiet:    make(chan struct{}),
		release:  make(chan struct{}),
	}
}

func (s *quietLogStream) Context() context.Context { return s.ctx }

func (s *quietLogStream) Send(query *pb.DeviceLogsQuery) error {
	s.sent = append(s.sent, query)
	return nil
}

func (s *quietLogStream) Recv() (*pb.DeviceLogsMessage, error) {
	if len(s.incoming) > 0 {
		next := s.incoming[0]
		s.incoming = s.incoming[1:]
		return next, nil
	}
	s.quietOnce.Do(func() { close(s.quiet) })
	<-s.release
	return nil, io.EOF
}

// unblock ends a read the handler left outstanding, which is what the gRPC
// transport does for the real stream once the handler has returned.
func (s *quietLogStream) unblock() { s.releaseOnce.Do(func() { close(s.release) }) }

func attach(id string) *pb.DeviceLogsMessage {
	return &pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Attach{
		Attach: &pb.DeviceLogsAttach{SessionId: id},
	}}
}

func content(text string) *pb.DeviceLogsMessage {
	return &pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Content{
		Content: devicelogs.EncodeResponse(devicelogs.Payload{Content: text}),
	}}
}

func result(code pb.DeviceLogResultCode) *pb.DeviceLogsMessage {
	return &pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Result{
		Result: &pb.DeviceLogResult{Code: code},
	}}
}

// deviceCertificate builds the verified peer certificate of an enrolled
// device. The TLS layer is what verifies the chain; the handler reads only the
// subject and the organization extension.
func deviceCertificate(t *testing.T, commonName string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// newLogServer returns a server whose peer is an enrolled device.
func newLogServer(t *testing.T, registry *logsession.Registry) (*AgentGrpcServer, context.Context) {
	t.Helper()
	caConfig := cacfg.NewDefault(t.TempDir())
	cert := deviceCertificate(t, caConfig.DeviceCommonNamePrefix+testDeviceFingerprint)

	ctx := peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{cert},
			VerifiedChains:   [][]*x509.Certificate{{cert}},
		}},
	})
	return &AgentGrpcServer{
		log:         logrus.New(),
		ca:          crypto.NewCAClient(caConfig, nil),
		logSessions: registry,
	}, ctx
}

func grpcCode(t *testing.T, err error) codes.Code {
	t.Helper()
	st, ok := status.FromError(err)
	require.True(t, ok, "expected a gRPC status, got %v", err)
	return st.Code()
}

func TestServeDeliversTheQueryAndStreamsTheRecords(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	request := &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_File{File: &pb.FileLogParams{Path: "/var/log/messages"}}}
	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, request)
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{
		attach(session.ID),
		content("one\n"),
		content("two\n"),
		result(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK),
	}}

	require.NoError(server.Serve(stream))

	require.Len(stream.sent, 1)
	require.Equal("/var/log/messages", stream.sent[0].GetRequest().GetFile().GetPath())

	var seen []string
	var terminal *logsession.Result
	for record := range session.Records {
		if record.Terminal() {
			terminal = record.Result
			continue
		}
		seen = append(seen, record.Payload.Content)
	}
	require.Equal([]string{"one\n", "two\n"}, seen)
	require.NotNil(terminal)
	require.Equal(devicelogs.ResultOK, terminal.Code)
	require.Equal(0, registry.Len(), "the session should be gone once the stream ends")
}

func TestServeRefusesASessionBelongingToAnotherDevice(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, "some-other-device", &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID)}}
	err = server.Serve(stream)
	require.Error(err)
	require.Equal(codes.PermissionDenied, grpcCode(t, err))
	require.Empty(stream.sent, "the query must not leave the service before the binding is proved")

	_, err = registry.Claim(session.ID, uuid.Nil, "some-other-device")
	require.NoError(err, "a refused claim must not consume the session")
}

func TestServeRefusesASessionFromAnotherOrganization(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.New(), testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID)}}
	err = server.Serve(stream)
	require.Equal(codes.PermissionDenied, grpcCode(t, err))
	require.Empty(stream.sent)
}

func TestServeRefusesAnUnknownOrReplayedIdentifier(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	first := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{
		attach(session.ID),
		result(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK),
	}}
	require.NoError(server.Serve(first))

	replay := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID)}}
	require.Equal(codes.NotFound, grpcCode(t, server.Serve(replay)))

	unknown := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach("never-issued")}}
	require.Equal(codes.NotFound, grpcCode(t, server.Serve(unknown)))
}

func TestServeRefusesAMalformedOpening(t *testing.T) {
	testCases := []struct {
		name     string
		incoming []*pb.DeviceLogsMessage
		recvErr  error
	}{
		{name: "When the stream carries nothing it should be refused", recvErr: context.Canceled},
		{name: "When the first message is content it should be refused", incoming: []*pb.DeviceLogsMessage{content("x\n")}},
		{name: "When the attach names no session it should be refused", incoming: []*pb.DeviceLogsMessage{attach("")}},
		{name: "When the first message is empty it should be refused", incoming: []*pb.DeviceLogsMessage{{}}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			registry := logsession.NewRegistry()
			server, ctx := newLogServer(t, registry)

			stream := &scriptedLogStream{ctx: ctx, incoming: tc.incoming, recvErr: tc.recvErr}
			err := server.Serve(stream)
			require.Error(err)
			require.Equal(codes.InvalidArgument, grpcCode(t, err))
		})
	}
}

func TestServeBoundsTheWaitForTheAttach(t *testing.T) {
	require := require.New(t)
	server, ctx := newLogServer(t, logsession.NewRegistry())
	server.logAttachTimeout = 20 * time.Millisecond

	stream := newQuietLogStream(ctx)
	defer stream.unblock()
	require.Equal(codes.DeadlineExceeded, grpcCode(t, server.Serve(stream)))
}

func TestServeRefusesASecondAttach(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID), attach(session.ID)}}
	require.Equal(codes.InvalidArgument, grpcCode(t, server.Serve(stream)))
}

func TestServeRefusesUndecodableContent(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{
		attach(session.ID),
		// Content absent rather than empty: a malformed message, not an empty result.
		{Message: &pb.DeviceLogsMessage_Content{Content: &pb.DeviceLogContent{}}},
	}}
	require.Equal(codes.InvalidArgument, grpcCode(t, server.Serve(stream)))
}

func TestServeEndsWhenTheCallerHasGone(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	// Drop the caller before the device sends anything.
	registry.Close(session)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID)}, endless: true}

	// Claiming a closed session is refused outright, which is the first line
	// of defence; a session released mid-stream is covered below.
	require.Equal(codes.NotFound, grpcCode(t, server.Serve(stream)))
}

func TestServeStopsWhenTheCallerIsReleasedMidStream(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{ctx: ctx, incoming: []*pb.DeviceLogsMessage{attach(session.ID)}, endless: true}

	done := make(chan error, 1)
	go func() { done <- server.Serve(stream) }()

	// Fill the buffer, then abandon the session the way a disconnecting caller
	// does.
	for i := 0; i < logsession.RecordBuffer; i++ {
		<-session.Records
	}
	registry.Close(session)

	require.NoError(<-done, "a device must not be left writing to a reader that has gone")
}

func TestServeStopsWhenTheCallerIsReleasedAndNoRecordFollows(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := newQuietLogStream(ctx, attach(session.ID))
	t.Cleanup(stream.unblock)

	done := make(chan error, 1)
	go func() { done <- server.Serve(stream) }()

	// Wait until the device has been asked for a record and has none to give,
	// which is the state a followed log sits in between lines.
	select {
	case <-stream.quiet:
	case <-time.After(5 * time.Second):
		require.Fail("the handler never reached the receive loop")
	}

	// Abandon the session the way a disconnecting caller does. No further
	// record is ever sent.
	registry.Close(session)

	select {
	case err := <-done:
		require.NoError(err, "a released session should end the stream on its own")
	case <-time.After(5 * time.Second):
		require.Fail("the handler was left waiting for a record that was never coming")
	}

	require.Len(stream.sent, 1, "the query should have been handed over before the loop began")

	_, ok := <-session.Records
	require.False(ok, "the records channel should be closed once the stream ends")
	require.Equal(0, registry.Len(), "the session should not outlive the stream")
}

func TestLogSessionsIsTheRegistryTheServerWasBuiltWith(t *testing.T) {
	registry := logsession.NewRegistry()
	server, _ := newLogServer(t, registry)
	require.Same(t, registry, server.LogSessions())
}

func TestLogSessionsIsAbsentOnAServerBuiltWithoutARegistry(t *testing.T) {
	require.Nil(t, (&AgentGrpcServer{}).LogSessions())
}

func TestServeReleasesTheReaderWhenTheQueryCannotBeHandedOver(t *testing.T) {
	require := require.New(t)
	registry := logsession.NewRegistry()
	server, ctx := newLogServer(t, registry)

	session, err := registry.Create(uuid.Nil, testDeviceFingerprint, &pb.DeviceLogRequest{
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
	})
	require.NoError(err)

	stream := &scriptedLogStream{
		ctx:      ctx,
		incoming: []*pb.DeviceLogsMessage{attach(session.ID)},
		sendErr:  context.Canceled,
	}
	require.Error(server.Serve(stream))

	// A reader waiting for the first message must learn at once that none is
	// coming, rather than waiting out its whole budget.
	select {
	case _, ok := <-session.Records:
		require.False(ok, "the records channel should be closed, not written to")
	case <-time.After(5 * time.Second):
		require.Fail("the reader was left waiting after the query could not be handed over")
	}
}
