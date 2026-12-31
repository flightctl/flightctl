package reporter

import (
	"context"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
)

func TestUnaryRPCCallsHaveDeadline(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := instancev1.NewMockInstanceServiceClient(ctrl)
	rpcClient := &grpcClient{client: client, rpcTimeout: time.Minute}

	registerRequest := &instancev1.RegisterRequest{InstanceId: "instance-id"}
	client.EXPECT().Register(gomock.Any(), registerRequest).DoAndReturn(
		func(ctx context.Context, _ *instancev1.RegisterRequest, _ ...grpc.CallOption) (*instancev1.RegisterResponse, error) {
			requireRPCTimeout(t, ctx, time.Minute)
			return &instancev1.RegisterResponse{}, nil
		})
	_, err := rpcClient.Register(context.Background(), registerRequest)
	require.NoError(t, err)

	registrationRequest := &instancev1.GetRegistrationRequest{InstanceId: "instance-id"}
	client.EXPECT().GetRegistration(gomock.Any(), registrationRequest).DoAndReturn(
		func(ctx context.Context, _ *instancev1.GetRegistrationRequest, _ ...grpc.CallOption) (*instancev1.GetRegistrationResponse, error) {
			requireRPCTimeout(t, ctx, time.Minute)
			return &instancev1.GetRegistrationResponse{}, nil
		})
	_, err = rpcClient.GetRegistration(context.Background(), registrationRequest)
	require.NoError(t, err)
}

func requireRPCTimeout(t *testing.T, ctx context.Context, expected time.Duration) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	require.True(t, ok, "unary RPC context must have a deadline")
	require.WithinDuration(t, time.Now().Add(expected), deadline, 2*time.Second)
}
