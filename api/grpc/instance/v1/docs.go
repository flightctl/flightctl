package instancev1

//go:generate go install -mod=readonly -modfile=../../../../tools/go.mod google.golang.org/protobuf/cmd/protoc-gen-go
//go:generate go install -mod=readonly -modfile=../../../../tools/go.mod google.golang.org/grpc/cmd/protoc-gen-go-grpc
//go:generate env PATH=../../../../bin:$PATH protoc --proto_path=../../include --proto_path=. --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative instance.proto
//go:generate go run -modfile=../../../../tools/go.mod go.uber.org/mock/mockgen -source=instance_grpc.pb.go -destination=mock_instance_service.go -package=instancev1
