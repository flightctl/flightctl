package integrationstack

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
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
	redisManagerUser    = "flightctl-manager"
	redisDataDir        = "/tmp/flightctl-redis"
)

// failedLocks keeps the files of locks that could not be released safely reachable until process
// exit. Otherwise the os.File finalizer could close one and let another lease use the server.
var failedLocks struct {
	sync.Mutex
	unlock []func()
}

func retainLockUntilExit(unlock func()) {
	failedLocks.Lock()
	defer failedLocks.Unlock()
	failedLocks.unlock = append(failedLocks.unlock, unlock)
}

// redisScript keeps a server running on each port it is given. Each start gets a new empty data
// directory, so a SAVE in one server cannot leak into another server when it restarts. The ACL
// file keeps a management user that lease credential changes do not affect.
const redisScript = `
trap 'exit 0' TERM INT
for port in "$@"; do
	while :; do
		dir="` + redisDataDir + `-$port"
		rm -rf "$dir"
		mkdir -p "$dir"
		printf '%s' "$REDIS_ACL" > "$dir/users.acl"
		redis-server --port "$port" --save "" --appendonly no --dir "$dir" --aclfile "$dir/users.acl" || sleep 1
	done &
done
wait
`

// RedisPassword returns the Redis password for integration tests.
// Reads KV_PASSWORD, then FLIGHTCTL_KV_PASSWORD (same as make integration-test).
func RedisPassword() string {
	return envOrDefault("KV_PASSWORD", envOrDefault("FLIGHTCTL_KV_PASSWORD", defaultIntegrationPassword))
}

// redisManagerPassword derives the credential of the management user from the configured Redis
// password. Changing KV_PASSWORD therefore makes the management credential of an old stack fail.
func redisManagerPassword(redisPassword string) string {
	return redisSHA256("flightctl integration manager\x00" + redisPassword)
}

func redisSHA256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// redisACL returns an ACL file with the default user and a management user. Hashed passwords keep
// arbitrary password characters out of the ACL syntax. CONFIG SET requirepass changes only the
// default user, so per-lease credentials do not lock the stack manager out.
func redisACL(redisPassword string) string {
	return fmt.Sprintf("user default on #%s ~* &* +@all\nuser %s on #%s ~* &* +@all\n",
		redisSHA256(redisPassword), redisManagerUser, redisSHA256(redisManagerPassword(redisPassword)))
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
		Env:          map[string]string{"REDIS_ACL": redisACL(RedisPassword())},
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

// replaceRedis removes only the Redis container and starts it again with the configured
// credentials. Postgres, Alertmanager and their data are left alone.
func replaceRedis(ctx context.Context) error {
	if err := containers.RemoveContainerByName(RedisContainerName); err != nil {
		return fmt.Errorf("removing Redis container: %w", err)
	}
	return startRedis(ctx)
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

// LeaseRedis restarts a free Redis server of the running stack and returns its address and a
// password that belongs to this lease. No other lease gets that server until release is called or
// this process ends. Release restores the configured password, so a client using the lease
// password cannot reconnect afterwards.
func LeaseRedis(ctx context.Context) (host string, port uint, password string, release func(), err error) {
	globalPassword := RedisPassword()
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
			return "", 0, "", nil, err
		}
		manager, err := restartRedis(ctx, server, globalPassword)
		if err != nil {
			unlock()
			return "", 0, "", nil, fmt.Errorf("restarting Redis server %s: %w", server.address(), err)
		}
		leasePassword, err := randomRedisPassword()
		if err != nil {
			_ = manager.Close()
			unlock()
			return "", 0, "", nil, fmt.Errorf("generating Redis lease password: %w", err)
		}
		if err := manager.ConfigSet(ctx, "requirepass", leasePassword).Err(); err != nil {
			_ = manager.Close()
			unlock()
			return "", 0, "", nil, fmt.Errorf("setting Redis lease password for %s: %w", server.address(), err)
		}
		_ = manager.Close()

		var once sync.Once
		release = func() {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), redisRestartTimeout)
				defer cancel()
				if err := resetRedisDefaultPassword(ctx, server, globalPassword); err != nil {
					logrus.Warnf("Restoring the Redis password for %s: %v; restarting the server", server.address(), err)
					// A restart rewrites the ACL file and restores the global default password. If that
					// fails too, keep the lock so no other lease can use the server.
					restartCtx, restartCancel := context.WithTimeout(context.Background(), redisRestartTimeout)
					manager, restartErr := restartRedis(restartCtx, server, globalPassword)
					restartCancel()
					if restartErr != nil {
						retainLockUntilExit(unlock)
						logrus.Errorf("Restarting Redis server %s after a failed password restore: %v; keeping it locked", server.address(), restartErr)
						return
					}
					_ = manager.Close()
				}
				unlock()
			})
		}
		return server.Host, server.Port, leasePassword, release, nil
	}
	return "", 0, "", nil, errors.New("the integration stack has no free Redis server")
}

func randomRedisPassword() (string, error) {
	bytes := make([]byte, 24)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func redisManagerClient(server endpoint, globalPassword string) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:        server.address(),
		Username:    redisManagerUser,
		Password:    redisManagerPassword(globalPassword),
		MaxRetries:  -1,
		DialTimeout: time.Second,
	})
}

// restartRedis restarts server and returns a connected management client. The management user is
// independent of the per-lease default-user password.
func restartRedis(ctx context.Context, server endpoint, globalPassword string) (*redis.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, redisRestartTimeout)
	defer cancel()
	client := redisManagerClient(server, globalPassword)

	var previous string
	var err error
	for {
		previous, err = redisRunID(ctx, client)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			_ = client.Close()
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	// The server ends the connection instead of replying. The new run ID proves that it restarted.
	_ = client.ShutdownNoSave(ctx).Err()
	for {
		current, err := redisRunID(ctx, client)
		if err == nil && current != previous {
			return client, nil
		}
		select {
		case <-ctx.Done():
			_ = client.Close()
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func resetRedisDefaultPassword(ctx context.Context, server endpoint, globalPassword string) error {
	client := redisManagerClient(server, globalPassword)
	defer client.Close()
	for {
		err := client.ConfigSet(ctx, "requirepass", globalPassword).Err()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// redisServersUsePassword reports whether every server accepts the management credential derived
// from password. This checks that the stack was created with the configured KV_PASSWORD, without
// being affected by per-lease default-user credentials.
func redisServersUsePassword(ctx context.Context, servers []endpoint, password string) bool {
	if len(servers) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, redisRestartTimeout)
	defer cancel()
	for _, server := range servers {
		if !redisServerAcceptsPassword(ctx, server, password) {
			return false
		}
	}
	return true
}

func redisServerAcceptsPassword(ctx context.Context, server endpoint, password string) bool {
	client := redisManagerClient(server, password)
	defer client.Close()
	for {
		err := client.Ping(ctx).Err()
		if err == nil {
			return true
		}
		if isRedisAuthError(err) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func isRedisAuthError(err error) bool {
	var redisErr redis.Error
	if !errors.As(err, &redisErr) {
		return false
	}
	message := redisErr.Error()
	return strings.HasPrefix(message, "WRONGPASS ") || strings.HasPrefix(message, "NOAUTH ") ||
		strings.Contains(message, "unauthenticated")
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
