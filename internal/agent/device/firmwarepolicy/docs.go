package firmwarepolicy

//go:generate go run -modfile=../../../../tools/go.mod go.uber.org/mock/mockgen -source=manager.go -destination=mock_policy_client.go -package=firmwarepolicy
