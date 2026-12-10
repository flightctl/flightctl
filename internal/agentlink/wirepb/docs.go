// Package wirepb holds the generated bindings for the agent link wire
// schema. The schema defines messages only, so no gRPC service stubs are
// generated and nothing here depends on a gRPC runtime.
package wirepb

//go:generate go install -mod=readonly -modfile=../../../tools/go.mod google.golang.org/protobuf/cmd/protoc-gen-go
//go:generate env PATH=../../../bin:$PATH protoc --go_out=. --go_opt=paths=source_relative agent_link.proto
