package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// newMultiLangRegistry registers Go + TypeScript for tests that exercise
// cross-language contracts (e.g. TS consumer → Go provider).
func newMultiLangRegistry() *parser.Registry {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	return reg
}

// writeSharedWorkspaceYAML drops a `.gortex.yaml` into dir declaring
// `workspace: shared-test` and `project: shared-test`. The cross-
// repo bridge tests in this file exercise the boundary's positive
// case: two distinct repos in the SAME (workspace, project) must
// produce CrossRepo provider/consumer pairs. The defaults
// (workspace = repo-name, project = repo-name) put each repo in its
// own bucket; without explicit shared slugs the matcher (correctly)
// declines to pair them. The shared-project declaration is the
// explicit "yes, these repos are one logical service" opt-in.
func writeSharedWorkspaceYAML(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"),
		[]byte("workspace: shared-test\nproject: shared-test\n"), 0o644))
}

// setupGoTopicPublisherRepo writes a minimal Go package that calls
// p.Produce("user.created", ...) — Kafka producer idiom — from
// inside a named function. Pairs with setupGoTopicSubscriberRepo on
// the same broker (Kafka) so the matcher's broker-aware bucket
// keys see them as the same topic identity.
func setupGoTopicPublisherRepo(t *testing.T, name, topic string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeSharedWorkspaceYAML(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/"+name+"\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pub.go"), []byte(
		"package main\n\nfunc publishEvent(p Producer) {\n\tp.Produce(\""+topic+"\", nil)\n}\n\ntype Producer interface{ Produce(topic string, v any) error }\n",
	), 0o644))
	return dir
}

// setupGoTopicSubscriberRepo mirrors the publisher: a Go function
// calling c.SubscribeTopics([]string{"user.created"}) — the
// confluent-kafka-go Consumer idiom — so the broker tag aligns
// with the publisher's Kafka contract.
func setupGoTopicSubscriberRepo(t *testing.T, name, topic string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeSharedWorkspaceYAML(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/"+name+"\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub.go"), []byte(
		"package main\n\nfunc consumeEvent(c Consumer) {\n\tc.SubscribeTopics([]string{\""+topic+"\"}, nil)\n}\n\ntype Consumer interface{ SubscribeTopics(topics []string, rb any) error }\n",
	), 0o644))
	return dir
}

// setupGRPCProtoProviderRepo writes a repo containing:
//   - a .proto file declaring service Users with one RPC
//   - a Go implementation file with UsersServer.GetUser as the handler
//     and a pb.RegisterUsersServer registration site
//
// After indexing, the proto file produces a provider contract
// "grpc::Users::GetUser" whose SymbolID is initially empty.
// BindProviderSymbols should resolve it to UsersServer.GetUser.
func setupGRPCProtoProviderRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "proto"), 0o755))
	writeSharedWorkspaceYAML(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/"+name+"\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "proto", "users.proto"), []byte(`syntax = "proto3";
package users;

service Users {
	rpc GetUser (GetUserRequest) returns (GetUserResponse);
}

message GetUserRequest { string id = 1; }
message GetUserResponse { string name = 1; }
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.go"), []byte(`package main

import "context"

type UsersServer struct{}

func (s *UsersServer) GetUser(ctx context.Context, req *GetUserRequest) (*GetUserResponse, error) {
	return &GetUserResponse{Name: "Alice"}, nil
}

type GetUserRequest struct{ Id string }
type GetUserResponse struct{ Name string }

func register(grpcServer interface{}) {
	pb.RegisterUsersServer(grpcServer, &UsersServer{})
}
`), 0o644))
	return dir
}

// setupGRPCGoConsumerRepo mirrors the real pattern: establish
// userClient via pb.NewUsersClient(conn), then invoke the RPC as a
// method call. The two-pass extractor emits grpc::Users::GetUser
// with SymbolID on the calling function.
func setupGRPCGoConsumerRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeSharedWorkspaceYAML(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/"+name+"\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

import (
	"context"
	"example.com/pb"
)

func callUsers(ctx context.Context, conn interface{}) {
	userClient := pb.NewUsersClient(conn)
	_, _ = userClient.GetUser(ctx, &pb.GetUserRequest{Id: "x"})
}
`), 0o644))
	return dir
}
