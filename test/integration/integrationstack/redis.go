package integrationstack

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The stack runs a few Redis servers in one container. LeaseRedis gives a test process one of them
// and restarts it first, so it is as empty as a new container but costs neither starting nor removing one.

// RedisImage is the Redis version that integration tests run against.
const RedisImage = "docker.io/library/redis:7-alpine"

const (
	// redisServers covers the default number of test processes plus specs that need a second server.
	redisServers        = 8
	redisFirstPort      = 7001
	redisRestartTimeout = 10 * time.Second
)

// redisScript keeps a server running on each port it is given. A server that was shut down starts
// again; one that fails is retried at a slower pace.
const redisScript = `
trap 'exit 0' TERM INT
for port in "$@"; do
	while :; do
		redis-server --port "$port" --requirepass "$REDIS_PASSWORD" --save "" --appendonly no || sleep 1
	done &
done
wait
`

// RedisPassword returns the Redis password for integration tests.
// Reads KV_PASSWORD, then FLIGHTCTL_KV_PASSWORD (same as make integration-test).
func RedisPassword() string {
	return envOrDefault("KV_PASSWORD", envOrDefault("FLIGHTCTL_KV_PASSWORD", defaultIntegrationPassword))
}

func startRedis(ctx context.Context) error {
	cmd := []string{"sh", "-c", redisScript, "sh"}
	exposed := make([]string, redisServers)
	for i := range redisServers {
		cmd = append(cmd, fmt.Sprint(redisFirstPort+i))
		exposed[i] = redisContainerPort(i)
	}
	// Tests reach Redis through its published ports, so the runtime's default network is enough.
	_, err := containers.GenericStart(ctx, testcontainers.ContainerRequest{
		Image:        RedisImage,
		Name:         RedisContainerName,
		ExposedPorts: exposed,
		Cmd:          cmd,
		Env:          map[string]string{"REDIS_PASSWORD": RedisPassword()},
		WaitingFor: wait.ForLog("Ready to accept connections").WithOccurrence(redisServers).
			WithPollInterval(20 * time.Millisecond).WithStartupTimeout(60 * time.Second),
		SkipReaper: true,
	}, true)
	if err != nil {
		return fmt.Errorf("redis container: %w", err)
	}
	logrus.Info("Redis integration container is up")
	return nil
}

func redisContainerPort(server int) string {
	return fmt.Sprintf("%d/tcp", redisFirstPort+server)
}

// lookupRedisServers returns the published addresses of all servers in the Redis container.
func lookupRedisServers() ([]endpoint, bool) {
	var servers []endpoint
	found := queryPublishedPorts(func(output string) bool {
		servers = nil
		for i := range redisServers {
			for line := range strings.Lines(output) {
				address, ok := strings.CutPrefix(line, redisContainerPort(i)+" -> ")
				if !ok {
					continue
				}
				if host, port, ok := parseHostPort(address); ok {
					servers = append(servers, endpoint{Host: host, Port: port})
					break
				}
			}
		}
		return len(servers) == redisServers
	}, RedisContainerName)
	return servers, found
}

// LeaseRedis restarts a free Redis server of the running stack and returns its address. No other
// lease gets that server until release is called or this process ends.
func LeaseRedis(ctx context.Context) (host string, port uint, release func(), err error) {
	servers := verifiedRedisServers()
	// A suite may call EnsureRunning in its first process only.
	if servers == nil && useRecordedStack(ctx) {
		servers = verifiedRedisServers()
	}
	for i, server := range servers {
		unlock, err := lockFile(filepath.Join("/tmp", fmt.Sprintf("%s-%d.lock", RedisContainerName, i)), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			return "", 0, nil, err
		}
		if err := restartRedis(ctx, server); err != nil {
			unlock()
			return "", 0, nil, fmt.Errorf("restarting Redis server %s: %w", server.address(), err)
		}
		return server.Host, server.Port, unlock, nil
	}
	return "", 0, nil, errors.New("the integration stack has no free Redis server")
}

func restartRedis(ctx context.Context, server endpoint) error {
	ctx, cancel := context.WithTimeout(ctx, redisRestartTimeout)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: server.address(), Password: RedisPassword(), MaxRetries: -1})
	defer client.Close()

	previous, err := redisRunID(ctx, client)
	if err != nil {
		return err
	}
	// The server ends the connection instead of replying. The new run ID proves that it restarted.
	_ = client.ShutdownNoSave(ctx).Err()
	for {
		current, err := redisRunID(ctx, client)
		if err == nil && current != previous {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// redisRunID returns the random ID that a Redis server gives itself on every start.
func redisRunID(ctx context.Context, client *redis.Client) (string, error) {
	info, err := client.Info(ctx, "server").Result()
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(info) {
		if id, ok := strings.CutPrefix(line, "run_id:"); ok {
			return strings.TrimSpace(id), nil
		}
	}
	return "", errors.New("redis reports no run ID")
}
