package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncodeRequestRejectsIdentifiersThatAreNotValidUTF8(t *testing.T) {
	// json.Marshal rewrites invalid UTF-8 as U+FFFD instead of failing, so
	// without this check the composed message passes the UTF-8 bound while
	// carrying a routing key that is no longer the one the caller gave.
	// The rejection has to happen in encoding, which is before the request
	// is registered or enqueued.
	badID := string([]byte{0x61, 0xff, 0x62})

	testCases := []struct {
		name   string
		id     string
		method string
	}{
		{
			name:   "When the id is not valid UTF-8 it should refuse to compose",
			id:     badID,
			method: "test.method",
		},
		{
			name:   "When the method is not valid UTF-8 it should refuse to compose",
			id:     "req-1",
			method: string([]byte{0x6d, 0xfe}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			_, err := EncodeRequest(OriginAgent, tc.id, tc.method, nil, nil)
			require.Error(err)
			require.Contains(err.Error(), "not valid UTF-8")
		})
	}
}

func TestEncodeRequestKeepsAValidIdentifierByteForByte(t *testing.T) {
	// The counterpart: a valid identifier must survive encoding unchanged,
	// so the originator can match the reply against what it registered.
	require := require.New(t)

	msg, err := EncodeRequest(OriginAgent, "req-ü-1", "test.method", nil, nil)
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Equal("req-ü-1", env.ID)
	require.Equal("test.method", env.Method)
}
