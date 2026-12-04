package kvstore

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// StreamEntry represents a single entry in a Redis stream
type StreamEntry struct {
	ID    string
	Value []byte
}

type KVStore interface {
	Close()
	Set(ctx context.Context, key string, value []byte, expiration time.Duration) error
	SetNX(ctx context.Context, key string, value []byte) (bool, error)
	SetIfGreater(ctx context.Context, key string, newVal int64) (bool, error)
	Get(ctx context.Context, key string) ([]byte, error)
	GetOrSetNX(ctx context.Context, key string, value []byte) ([]byte, error)
	DeleteKeysForTemplateVersion(ctx context.Context, key string) error
	DeleteAllKeys(ctx context.Context) error
	PrintAllKeys(ctx context.Context) // For debugging
	// Stream operations for log streaming
	StreamAdd(ctx context.Context, key string, value []byte) (string, error)
	StreamRange(ctx context.Context, key string, start, stop string) ([]StreamEntry, error)
	StreamRead(ctx context.Context, key string, lastID string, block time.Duration, count int64) ([]StreamEntry, error)
	SetExpire(ctx context.Context, key string, expiration time.Duration) error
	Delete(ctx context.Context, key string) error

	// ExpireIfMatch refreshes a key's TTL only if its current value equals
	// expected. It returns false when the key is absent or has been taken
	// over by another writer.
	ExpireIfMatch(ctx context.Context, key string, expected []byte, expiration time.Duration) (bool, error)
	// DeleteIfMatch deletes a key only if its current value equals expected.
	// It returns false when the key is absent or has been taken over by
	// another writer.
	DeleteIfMatch(ctx context.Context, key string, expected []byte) (bool, error)

	// Exists reports whether a key is present, whatever its type. It is how a
	// reader observes that a heartbeat-driven TTL has lapsed on a key it
	// cannot Get, such as a stream.
	Exists(ctx context.Context, key string) (bool, error)

	// StreamAddBounded appends to a stream only while that stream holds fewer
	// than maxLen entries, and reports whether the entry was accepted.
	//
	// It rejects rather than trims. A capacity bound enforced by trimming
	// would silently discard an entry some other request is owed, so a
	// publication that would exceed the bound fails and its request is
	// refused before it is accepted.
	StreamAddBounded(ctx context.Context, key string, value []byte, maxLen int64) (string, bool, error)

	// StreamDelete removes specific entries from a stream, which is how a
	// consumer reclaims the capacity of the work it has finished. A stream
	// bounded by rejecting at a length it never falls back below would stop
	// accepting work permanently once that many entries had ever passed
	// through it.
	StreamDelete(ctx context.Context, key string, ids ...string) error

	// StreamAddWithTTL creates the stream if absent, appends one entry, and
	// sets the key's TTL -- in one step, so a created key is never left
	// without an expiry.
	StreamAddWithTTL(ctx context.Context, key string, value []byte, expiration time.Duration) (string, error)

	// StreamAppendIfExists appends one entry and refreshes the TTL only if the
	// stream is already present, reporting whether it was.
	//
	// Appending must not resurrect a key that has been released or has
	// expired: recreating it would produce a stream with no reader and, since
	// every append refreshes the TTL, one that need never expire.
	StreamAppendIfExists(ctx context.Context, key string, value []byte, expiration time.Duration) (string, bool, error)

	// CompareAndSwapGuarded sets key to next, with the given TTL, only if key
	// currently holds expected and -- when guardKey is non-empty -- guardKey
	// currently holds guardExpected. A zero expiration keeps the key's
	// existing TTL rather than clearing it.
	//
	// The guard is what makes this more than a compare-and-set: it evaluates a
	// predicate spanning two records in one atomic step, which is what a
	// one-way phase transition predicated on a separate ownership record
	// needs. An absent key never matches, so absence is refusal and never
	// permission to create the state fresh.
	CompareAndSwapGuarded(ctx context.Context, key string, expected, next []byte, expiration time.Duration, guardKey string, guardExpected []byte) (bool, error)
}

type kvStore struct {
	log                       logrus.FieldLogger
	client                    *redis.Client
	getSetNxScript            *redis.Script
	setIfGreaterScript        *redis.Script
	expireIfMatchScript       *redis.Script
	deleteIfMatchScript       *redis.Script
	streamAddBoundedScript    *redis.Script
	streamAddTTLScript        *redis.Script
	streamAppendExistsScript  *redis.Script
	compareAndSwapGuardScript *redis.Script
}

func NewKVStore(ctx context.Context, log logrus.FieldLogger, hostname string, port uint, password domain.SecureString) (KVStore, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/kvstore", "KVStore")
	defer span.End()

	client := redis.NewClient(&redis.Options{
		Addr:     fmt.Sprintf("%s:%d", hostname, port),
		Password: password.Value(),
		DB:       0,
	})

	// Enable tracing instrumentation.
	if err := redisotel.InstrumentTracing(client); err != nil {
		return nil, fmt.Errorf("failed to enable Redis tracing instrumentation: %w", err)
	}

	// Test the connection
	timeoutCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := client.Ping(timeoutCtx).Err(); err != nil {
		return nil, fmt.Errorf("failed to connect to KV store: %w", err)
	}
	log.Debug("successfully connected to the KV store")

	// Lua script to get the value if it exists, otherwise set and return it
	luaScript := redis.NewScript(`
		local value = redis.call('get', KEYS[1])
		if not value then
			redis.call('set', KEYS[1], ARGV[1], 'NX')
			value = ARGV[1]
		end
		return value
	`)

	// Lua script to set the key to a new value only if the current value is less than the new value
	setIfGreaterScript := redis.NewScript(`
local current = tonumber(redis.call("get", KEYS[1]))
local newval = tonumber(ARGV[1])
if not current or newval > current then
    redis.call("set", KEYS[1], newval)
    return 1
else
    return 0
end
`)

	// Lua script to refresh a key's TTL only if its current value is
	// unchanged, so only the writer that holds a key may keep it alive.
	expireIfMatchScript := redis.NewScript(`
local current = redis.call("get", KEYS[1])
if current == ARGV[1] then
    redis.call("pexpire", KEYS[1], ARGV[2])
    return 1
else
    return 0
end
`)

	// Lua script to delete a key only if its current value is unchanged, so
	// a writer cannot delete a key another writer has taken over.
	deleteIfMatchScript := redis.NewScript(`
local current = redis.call("get", KEYS[1])
if current == ARGV[1] then
    redis.call("del", KEYS[1])
    return 1
else
    return 0
end
`)

	// Lua script to append to a stream only while it is below a capacity
	// bound, returning an empty id when it is not. The length is read and the
	// entry appended in the same step, so two concurrent publishers cannot
	// both observe room for the last slot.
	streamAddBoundedScript := redis.NewScript(`
local len = redis.call("xlen", KEYS[1])
if len >= tonumber(ARGV[2]) then
    return ""
end
return redis.call("xadd", KEYS[1], "*", "log", ARGV[1])
`)

	// Lua script to create-or-append a stream entry and set the key's TTL
	// together, so a stream is never created without an expiry.
	streamAddTTLScript := redis.NewScript(`
local id = redis.call("xadd", KEYS[1], "*", "log", ARGV[1])
redis.call("pexpire", KEYS[1], ARGV[2])
return id
`)

	// Lua script to append and refresh the TTL only when the stream already
	// exists, so an append cannot resurrect a released key.
	streamAppendExistsScript := redis.NewScript(`
if redis.call("exists", KEYS[1]) == 0 then
    return ""
end
local id = redis.call("xadd", KEYS[1], "*", "log", ARGV[1])
redis.call("pexpire", KEYS[1], ARGV[2])
return id
`)

	// Lua script for a conditional write whose predicate spans two records:
	// the key must hold its expected value and, when a guard key is supplied,
	// that guard must hold its expected value too. An absent key yields false
	// from GET and so never matches.
	compareAndSwapGuardScript := redis.NewScript(`
local current = redis.call("get", KEYS[1])
if current ~= ARGV[1] then
    return 0
end
if #KEYS > 1 then
    local guard = redis.call("get", KEYS[2])
    if guard ~= ARGV[4] then
        return 0
    end
end
local ttl = tonumber(ARGV[3])
if ttl > 0 then
    redis.call("set", KEYS[1], ARGV[2], "PX", ttl)
else
    redis.call("set", KEYS[1], ARGV[2], "KEEPTTL")
end
return 1
`)

	return &kvStore{
		log:                       log,
		client:                    client,
		getSetNxScript:            luaScript,
		setIfGreaterScript:        setIfGreaterScript,
		expireIfMatchScript:       expireIfMatchScript,
		deleteIfMatchScript:       deleteIfMatchScript,
		streamAddBoundedScript:    streamAddBoundedScript,
		streamAddTTLScript:        streamAddTTLScript,
		streamAppendExistsScript:  streamAppendExistsScript,
		compareAndSwapGuardScript: compareAndSwapGuardScript,
	}, nil
}

func (s *kvStore) Close() {
	err := s.client.Close()
	if err != nil {
		s.log.Errorf("failed closing connection to KV store: %v", err)
	}
}

// Set stores a value and its expiration atomically, replacing any existing value.
func (s *kvStore) Set(ctx context.Context, key string, value []byte, expiration time.Duration) error {
	if err := s.client.Set(ctx, key, value, expiration).Err(); err != nil {
		return fmt.Errorf("failed storing key: %w", err)
	}
	return nil
}

func (s *kvStore) DeleteAllKeys(ctx context.Context) error {
	_, err := s.client.FlushAll(ctx).Result()
	if err != nil {
		return fmt.Errorf("failed deleting all keys: %w", err)
	}
	return nil
}

// Sets the key to value only if the key does Not eXist. Returns a boolean indicating if the value was updated by this call.
func (s *kvStore) SetNX(ctx context.Context, key string, value []byte) (bool, error) {
	success, err := s.client.SetNX(ctx, key, value, 0).Result()
	if err != nil {
		return false, fmt.Errorf("failed storing key: %w", err)
	}
	return success, nil
}

// Sets the key to value, only if the key does not already exist or if its current value is less than the new value.
func (s *kvStore) SetIfGreater(ctx context.Context, key string, newVal int64) (bool, error) {
	res, err := s.setIfGreaterScript.Run(ctx, s.client, []string{key}, newVal).Result()
	if err != nil {
		return false, err
	}
	return res.(int64) == 1, nil
}

// Gets the value for the specified key.
func (s *kvStore) Get(ctx context.Context, key string) ([]byte, error) {
	result, err := s.client.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed getting key: %w", err)
	}
	return result, nil
}

func (s *kvStore) GetOrSetNX(ctx context.Context, key string, value []byte) ([]byte, error) {
	result, err := s.getSetNxScript.Run(ctx, s.client, []string{key}, value).Result()
	if err != nil {
		return nil, fmt.Errorf("failed executing GetOrSetNX: %w", err)
	}

	// Convert the result to a byte slice
	switch v := result.(type) {
	case string:
		return []byte(v), nil
	case []byte:
		return v, nil
	default:
		return nil, fmt.Errorf("unexpected type for result: %T", result)
	}
}

func (s *kvStore) DeleteKeysForTemplateVersion(ctx context.Context, key string) error {
	pattern := fmt.Sprintf("%s*", key)
	iter := s.client.Scan(ctx, 0, pattern, 0).Iterator()

	var keys []string
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("failed listing keys: %w", err)
	}

	if len(keys) > 0 {
		if err := s.client.Del(ctx, keys...).Err(); err != nil {
			return fmt.Errorf("failed deleting keys: %w", err)
		}
	}

	return nil
}

func (s *kvStore) PrintAllKeys(ctx context.Context) {
	var keys []string
	iter := s.client.Scan(ctx, 0, "*", 0).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		fmt.Printf("failed listing keys: %v\n", err)
		return
	}
	fmt.Printf("Keys: %v\n", keys)
}

// StreamAdd adds a value to a Redis stream and returns the message ID
// Uses "*" to auto-generate ID (timestamp-based)
func (s *kvStore) StreamAdd(ctx context.Context, key string, value []byte) (string, error) {
	id, err := s.client.XAdd(ctx, &redis.XAddArgs{
		Stream: key,
		ID:     "*", // Auto-generate ID
		Values: map[string]interface{}{
			"log": value,
		},
	}).Result()
	if err != nil {
		return "", fmt.Errorf("failed to add to stream: %w", err)
	}
	return id, nil
}

// StreamRange returns a range of entries from a Redis stream
// start and stop can be "-" (beginning), "+" (end), or specific message IDs
func (s *kvStore) StreamRange(ctx context.Context, key string, start, stop string) ([]StreamEntry, error) {
	entries, err := s.client.XRange(ctx, key, start, stop).Result()
	if err != nil {
		if err == redis.Nil {
			return []StreamEntry{}, nil
		}
		return nil, fmt.Errorf("failed to get stream range: %w", err)
	}

	result := make([]StreamEntry, 0, len(entries))
	for _, entry := range entries {
		// Extract the "log" field from the stream entry
		logValue, ok := entry.Values["log"].(string)
		if !ok {
			// Try as []byte
			if logBytes, ok := entry.Values["log"].([]byte); ok {
				result = append(result, StreamEntry{
					ID:    entry.ID,
					Value: logBytes,
				})
				continue
			}
			return nil, fmt.Errorf("unexpected type for log value: %T", entry.Values["log"])
		}
		result = append(result, StreamEntry{
			ID:    entry.ID,
			Value: []byte(logValue),
		})
	}
	return result, nil
}

// StreamRead reads entries from a Redis stream with blocking support
// lastID is the last message ID read (use "0" to read from beginning, "$" for new messages only)
// block is the blocking timeout (0 for non-blocking)
// count limits the number of entries returned (0 for no limit)
func (s *kvStore) StreamRead(ctx context.Context, key string, lastID string, block time.Duration, count int64) ([]StreamEntry, error) {
	args := &redis.XReadArgs{
		Streams: []string{key, lastID},
		Count:   count,
	}
	if block > 0 {
		args.Block = block
	}

	streams, err := s.client.XRead(ctx, args).Result()
	if err != nil {
		if err == redis.Nil {
			// Timeout or no data available
			return []StreamEntry{}, nil
		}
		return nil, fmt.Errorf("failed to read from stream: %w", err)
	}

	if len(streams) == 0 {
		return []StreamEntry{}, nil
	}

	// Extract entries from the first stream
	stream := streams[0]
	result := make([]StreamEntry, 0, len(stream.Messages))
	for _, msg := range stream.Messages {
		// Extract the "log" field from the stream entry
		logValue, ok := msg.Values["log"].(string)
		if !ok {
			// Try as []byte
			if logBytes, ok := msg.Values["log"].([]byte); ok {
				result = append(result, StreamEntry{
					ID:    msg.ID,
					Value: logBytes,
				})
				continue
			}
			return nil, fmt.Errorf("unexpected type for log value: %T", msg.Values["log"])
		}
		result = append(result, StreamEntry{
			ID:    msg.ID,
			Value: []byte(logValue),
		})
	}
	return result, nil
}

// SetExpire sets an expiration time on a key
func (s *kvStore) SetExpire(ctx context.Context, key string, expiration time.Duration) error {
	if err := s.client.Expire(ctx, key, expiration).Err(); err != nil {
		return fmt.Errorf("failed to set expiration: %w", err)
	}
	return nil
}

// Delete deletes a key from Redis
func (s *kvStore) Delete(ctx context.Context, key string) error {
	if err := s.client.Del(ctx, key).Err(); err != nil {
		return fmt.Errorf("failed to delete key: %w", err)
	}
	return nil
}

// ExpireIfMatch refreshes a key's TTL only if its current value equals expected.
func (s *kvStore) ExpireIfMatch(ctx context.Context, key string, expected []byte, expiration time.Duration) (bool, error) {
	res, err := s.expireIfMatchScript.Run(ctx, s.client, []string{key}, expected, expiration.Milliseconds()).Result()
	if err != nil {
		return false, fmt.Errorf("failed to refresh key: %w", err)
	}
	return res.(int64) == 1, nil
}

// DeleteIfMatch deletes a key only if its current value equals expected.
func (s *kvStore) DeleteIfMatch(ctx context.Context, key string, expected []byte) (bool, error) {
	res, err := s.deleteIfMatchScript.Run(ctx, s.client, []string{key}, expected).Result()
	if err != nil {
		return false, fmt.Errorf("failed to delete key: %w", err)
	}
	return res.(int64) == 1, nil
}

// Exists reports whether a key is present, whatever its type.
func (s *kvStore) Exists(ctx context.Context, key string) (bool, error) {
	n, err := s.client.Exists(ctx, key).Result()
	if err != nil {
		return false, fmt.Errorf("failed checking key: %w", err)
	}
	return n > 0, nil
}

// StreamAddBounded appends to a stream only while it is below maxLen entries.
func (s *kvStore) StreamAddBounded(ctx context.Context, key string, value []byte, maxLen int64) (string, bool, error) {
	res, err := s.streamAddBoundedScript.Run(ctx, s.client, []string{key}, value, maxLen).Result()
	if err != nil {
		return "", false, fmt.Errorf("failed to add to bounded stream: %w", err)
	}
	id, err := scriptString(res)
	if err != nil {
		return "", false, fmt.Errorf("failed to add to bounded stream: %w", err)
	}
	if id == "" {
		return "", false, nil
	}
	return id, true, nil
}

// StreamDelete removes specific entries from a stream.
func (s *kvStore) StreamDelete(ctx context.Context, key string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.client.XDel(ctx, key, ids...).Err(); err != nil {
		return fmt.Errorf("failed deleting stream entries: %w", err)
	}
	return nil
}

// StreamAddWithTTL creates or appends to a stream and sets its TTL.
func (s *kvStore) StreamAddWithTTL(ctx context.Context, key string, value []byte, expiration time.Duration) (string, error) {
	res, err := s.streamAddTTLScript.Run(ctx, s.client, []string{key}, value, expiration.Milliseconds()).Result()
	if err != nil {
		return "", fmt.Errorf("failed to add to stream: %w", err)
	}
	id, err := scriptString(res)
	if err != nil {
		return "", fmt.Errorf("failed to add to stream: %w", err)
	}
	return id, nil
}

// StreamAppendIfExists appends and refreshes the TTL only if the stream exists.
func (s *kvStore) StreamAppendIfExists(ctx context.Context, key string, value []byte, expiration time.Duration) (string, bool, error) {
	res, err := s.streamAppendExistsScript.Run(ctx, s.client, []string{key}, value, expiration.Milliseconds()).Result()
	if err != nil {
		return "", false, fmt.Errorf("failed to append to stream: %w", err)
	}
	id, err := scriptString(res)
	if err != nil {
		return "", false, fmt.Errorf("failed to append to stream: %w", err)
	}
	if id == "" {
		return "", false, nil
	}
	return id, true, nil
}

// CompareAndSwapGuarded sets key to next only if key holds expected and, when
// guardKey is non-empty, guardKey holds guardExpected.
func (s *kvStore) CompareAndSwapGuarded(ctx context.Context, key string, expected, next []byte, expiration time.Duration, guardKey string, guardExpected []byte) (bool, error) {
	keys := []string{key}
	if guardKey != "" {
		keys = append(keys, guardKey)
	}
	res, err := s.compareAndSwapGuardScript.Run(ctx, s.client, keys,
		expected, next, expiration.Milliseconds(), guardExpected).Result()
	if err != nil {
		return false, fmt.Errorf("failed conditional write: %w", err)
	}
	n, ok := res.(int64)
	if !ok {
		return false, fmt.Errorf("unexpected type for conditional write result: %T", res)
	}
	return n == 1, nil
}

// scriptString normalizes the string a Lua script returned. Redis replies
// decode as string or []byte depending on the client's protocol version.
func scriptString(res any) (string, error) {
	switch v := res.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	case nil:
		return "", nil
	default:
		return "", fmt.Errorf("unexpected type for script result: %T", res)
	}
}
