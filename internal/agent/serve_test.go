package agent

import (
	"context"
	"crypto/tls"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
)

// An agent that is not approved asks for no client certificate, so the gate on
// each call is all that stands there. Logs is the agent's own streaming call;
// the health service is another one, which the gate must cover just the same.
func TestNothingAnswersBeforeApproval(t *testing.T) {
	a, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer(a.serverOptions()...)
	agentpb.RegisterAgentServer(s, &service{agent: a})
	grpc_health_v1.RegisterHealthServer(s, health.NewServer())
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := s.Serve(lis); err != nil {
			t.Log(err)
		}
	}()
	defer s.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, // a test client, to see what the agent refuses
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}()

	_, err = agentpb.NewAgentClient(conn).Ping(context.Background(), &agentpb.PingRequest{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("single call = %v", err)
	}
	logs, err := agentpb.NewAgentClient(conn).Logs(context.Background(), &agentpb.LogsRequest{Project: "p", Dir: "/d"})
	if err == nil {
		_, err = logs.Recv()
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("logs = %v", err)
	}
	stream, err := grpc_health_v1.NewHealthClient(conn).Watch(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("streaming call = %v", err)
	}
}
