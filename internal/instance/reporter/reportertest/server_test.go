package reportertest_test

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/instance/reporter/reportertest"
	fccrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestServerRegistrationAndApproval(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, certPEM, keyPEM := registerAndApprove(t, server)

	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: instanceID}},
	}))
	welcome, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, welcome.GetWelcome())
}

func TestServerRejectsMismatchedCSR(t *testing.T) {
	server := reportertest.NewServer(t)
	conn := dialBootstrap(t, server)
	defer conn.Close()

	_, privateKey, err := fccrypto.NewKeyPair()
	require.NoError(t, err)
	csr, err := fccrypto.MakeCSR(privateKey.(crypto.Signer), "instance:"+uuid.NewString())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	_, err = client.Register(ctx, &instancev1.RegisterRequest{
		InstanceId: uuid.NewString(),
		CsrPem:     string(csr),
	})
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestServerRejectsDifferentCSRForSameIdentity(t *testing.T) {
	server := reportertest.NewServer(t)
	conn := dialBootstrap(t, server)
	defer conn.Close()

	instanceID := uuid.NewString()
	_, firstKey, err := fccrypto.NewKeyPair()
	require.NoError(t, err)
	firstCSR, err := fccrypto.MakeCSR(firstKey.(crypto.Signer), "instance:"+instanceID)
	require.NoError(t, err)
	_, secondKey, err := fccrypto.NewKeyPair()
	require.NoError(t, err)
	secondCSR, err := fccrypto.MakeCSR(secondKey.(crypto.Signer), "instance:"+instanceID)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")
	client := instancev1.NewInstanceServiceClient(conn)

	_, err = client.Register(ctx, &instancev1.RegisterRequest{InstanceId: instanceID, CsrPem: string(firstCSR)})
	require.NoError(t, err)
	_, err = client.Register(ctx, &instancev1.RegisterRequest{InstanceId: instanceID, CsrPem: string(secondCSR)})
	require.Error(t, err)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
}

func TestServerRejectsInstanceCertificateForRegistration(t *testing.T) {
	server := reportertest.NewServer(t)
	certPEM, keyPEM := server.NewClientCertificate(t, "instance:"+uuid.NewString())
	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	_, err := client.Register(ctx, &instancev1.RegisterRequest{InstanceId: uuid.NewString()})
	require.Error(t, err)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestServerRejectsBootstrapCertificateForChannel(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, _, _ := registerAndApprove(t, server)

	conn := dialBootstrap(t, server)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	err = stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: instanceID}},
	})
	require.True(t, err == nil || errors.Is(err, io.EOF), "send hello: %v", err)
	_, err = stream.Recv()
	require.Error(t, err)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestServerRejectsUnregisteredInstanceCertificateForChannel(t *testing.T) {
	server := reportertest.NewServer(t)
	certPEM, keyPEM := server.NewClientCertificate(t, "instance:"+uuid.NewString())
	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	err = stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: uuid.NewString()}},
	})
	require.True(t, err == nil || errors.Is(err, io.EOF), "send hello: %v", err)
	_, err = stream.Recv()
	require.Error(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestServerReregistersAfterRevocation(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, _, _ := registerAndApprove(t, server)
	server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_REVOKED, "revoked")

	_, privateKey, err := fccrypto.NewKeyPair()
	require.NoError(t, err)
	csr, err := fccrypto.MakeCSR(privateKey.(crypto.Signer), "instance:"+instanceID)
	require.NoError(t, err)

	conn := dialBootstrap(t, server)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")
	client := instancev1.NewInstanceServiceClient(conn)

	_, err = client.Register(ctx, &instancev1.RegisterRequest{InstanceId: instanceID, CsrPem: string(csr)})
	require.NoError(t, err)
	registration, err := client.GetRegistration(ctx, &instancev1.GetRegistrationRequest{InstanceId: instanceID})
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_PENDING, registration.GetState())
	require.Empty(t, registration.GetCertificatePem())
}

func TestServerClearsCertificateWhenNotApproved(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, _, _ := registerAndApprove(t, server)
	server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_REJECTED, "rejected")

	conn := dialBootstrap(t, server)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")
	client := instancev1.NewInstanceServiceClient(conn)

	registration, err := client.GetRegistration(ctx, &instancev1.GetRegistrationRequest{InstanceId: instanceID})
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_REJECTED, registration.GetState())
	require.Empty(t, registration.GetCertificatePem())
	require.Equal(t, "rejected", registration.GetReason())
}

func TestServerRejectsParentMessages(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, certPEM, keyPEM := registerAndApprove(t, server)
	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: instanceID}},
	}))
	_, err = stream.Recv()
	require.NoError(t, err)

	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_ReportAck{ReportAck: &instancev1.ReportAck{ReportId: "parent-message"}},
	}))
	_, err = stream.Recv()
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestServerAcceptsErrorMessages(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, certPEM, keyPEM := registerAndApprove(t, server)
	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: instanceID}},
	}))
	_, err = stream.Recv()
	require.NoError(t, err)

	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Error{Error: &instancev1.Error{Code: "TEST", Message: "child error"}},
	}))
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Report{Report: &instancev1.DeviceReport{ReportId: "report-1"}},
	}))
	ack, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "report-1", ack.GetReportAck().GetReportId())
	require.Empty(t, ack.GetReportAck().GetResults())
}

func TestServerAcknowledgesDeviceReportsPerFingerprint(t *testing.T) {
	server := reportertest.NewServer(t)
	instanceID, certPEM, keyPEM := registerAndApprove(t, server)
	conn := dialWithCertificate(t, server, certPEM, keyPEM)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")

	client := instancev1.NewInstanceServiceClient(conn)
	stream, err := client.InstanceChannel(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Hello{Hello: &instancev1.Hello{InstanceId: instanceID}},
	}))
	_, err = stream.Recv()
	require.NoError(t, err)

	orgID := uuid.NewString()
	report := &instancev1.DeviceReport{
		ReportId:     "report-devices",
		Sequence:     7,
		Organization: orgID,
		Devices: []*instancev1.DeviceProjection{
			{
				Fingerprint:     "fingerprint-a",
				Name:            "device-a",
				SourceInstance:  instanceID,
				SourceOrg:       orgID,
				Labels:          map[string]string{"site": "factory-a"},
				StatusJson:      []byte(`{"summary":{"status":"Online"}}`),
				FleetRefJson:    []byte(`{"name":"fleet-a"}`),
				CatalogRefsJson: [][]byte{[]byte(`{"catalog":"default","item":"rhel-9"}`)},
				RepositoryRefsJson: [][]byte{
					[]byte(`{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}`),
				},
				Token: 101,
			},
			{
				Fingerprint:    "fingerprint-b",
				Name:           "device-b",
				SourceInstance: instanceID,
				SourceOrg:      orgID,
				Token:          102,
			},
		},
		Tombstones: []*instancev1.DeviceTombstone{{Fingerprint: "fingerprint-gone", Token: 103}},
	}
	require.NoError(t, stream.Send(&instancev1.InstanceChannelMessage{
		Payload: &instancev1.InstanceChannelMessage_Report{Report: report},
	}))
	ack, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "report-devices", ack.GetReportAck().GetReportId())
	require.Equal(t, []*instancev1.DeviceResult{
		{Fingerprint: "fingerprint-a", Status: instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, Token: 101, Name: "device-a"},
		{Fingerprint: "fingerprint-b", Status: instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, Token: 102, Name: "device-b"},
		{Fingerprint: "fingerprint-gone", Status: instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, Deleted: true, Token: 103, Name: "fingerprint-gone"},
	}, ack.GetReportAck().GetResults())

	records := server.Reports()
	require.Len(t, records, 1)
	require.Equal(t, instanceID, records[0].InstanceID)
	require.Equal(t, "report-devices", records[0].ReportID)
	require.True(t, proto.Equal(report, records[0].Report), "recorded report should match the sent report")
}

func TestServerUnsupportedVersion(t *testing.T) {
	server := reportertest.NewServer(t, reportertest.WithSupportedVersions("v1"))
	conn := dialBootstrap(t, server)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v9")

	client := instancev1.NewInstanceServiceClient(conn)
	_, err := client.Register(ctx, &instancev1.RegisterRequest{InstanceId: uuid.NewString()})
	require.Error(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err))

	var unsupported *instancev1.UnsupportedVersion
	for _, detail := range status.Convert(err).Details() {
		if value, ok := detail.(*instancev1.UnsupportedVersion); ok {
			unsupported = value
			break
		}
	}
	require.NotNil(t, unsupported)
	require.Equal(t, "v9", unsupported.GetRequestedVersion())
	require.Equal(t, []string{"v1"}, unsupported.GetSupportedVersions())
}

func registerAndApprove(t *testing.T, server *reportertest.Server) (string, []byte, []byte) {
	t.Helper()

	instanceID := uuid.NewString()
	_, privateKey, err := fccrypto.NewKeyPair()
	require.NoError(t, err)
	csr, err := fccrypto.MakeCSR(privateKey.(crypto.Signer), "instance:"+instanceID)
	require.NoError(t, err)
	keyPEM, err := fccrypto.PEMEncodeKey(privateKey)
	require.NoError(t, err)

	conn := dialBootstrap(t, server)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "flightctl-api-version", "v1")
	client := instancev1.NewInstanceServiceClient(conn)

	_, err = client.Register(ctx, &instancev1.RegisterRequest{
		InstanceId:     instanceID,
		CsrPem:         string(csr),
		DisplayName:    "child",
		ProductVersion: "1.6.0",
		CadenceSeconds: 300,
		Organizations: []*instancev1.ProposedOrganization{{
			Id:          uuid.NewString(),
			DisplayName: "Default",
		}},
	})
	require.NoError(t, err)

	server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")
	registration, err := client.GetRegistration(ctx, &instancev1.GetRegistrationRequest{InstanceId: instanceID})
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, registration.GetState())
	require.NotEmpty(t, registration.GetCertificatePem())
	return instanceID, []byte(registration.GetCertificatePem()), keyPEM
}

func dialBootstrap(t *testing.T, server *reportertest.Server) *grpc.ClientConn {
	t.Helper()
	certPEM, keyPEM := server.NewClientCertificate(t, "bootstrap:test")
	return dialWithCertificate(t, server, certPEM, keyPEM)
}

func dialWithCertificate(t *testing.T, server *reportertest.Server, certPEM, keyPEM []byte) *grpc.ClientConn {
	t.Helper()

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(server.CABundle()))

	conn, err := grpc.NewClient(server.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:      roots,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	})))
	require.NoError(t, err)
	return conn
}
