package idempotency

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
)

// errBudgetWriter is an io.Writer that accepts up to n bytes total and then
// fails. It is used to drive the error-handling branches of EncodeMsg by
// failing the underlying writer at every possible offset.
type errBudgetWriter struct {
	n int
}

var errWriteBudget = errors.New("write budget exhausted")

func (w *errBudgetWriter) Write(p []byte) (int, error) {
	if w.n <= 0 {
		return 0, errWriteBudget
	}
	if len(p) > w.n {
		k := w.n
		w.n = 0
		return k, errWriteBudget
	}
	w.n -= len(p)
	return len(p), nil
}

func populatedResponse() response {
	return response{
		Headers:     map[string][]string{"Content-Type": {"application/json"}, "X-Multi": {"a", "b", "c"}},
		Body:        []byte("hello world"),
		Replaced:    []string{"X-Multi", "X-Deleted"},
		Fingerprint: bytes.Repeat([]byte{0xab}, 32),
		StatusCode:  200,
	}
}

// Test_response_MarshalUnmarshal_Populated exercises the headers-map, body and
// status-code paths of MarshalMsg/UnmarshalMsg with non-empty data, including
// the clear()/reuse branch when unmarshaling into an already-populated value.
func Test_response_MarshalUnmarshal_Populated(t *testing.T) {
	t.Parallel()
	v := populatedResponse()
	bts, err := v.MarshalMsg(nil)
	require.NoError(t, err)

	// Unmarshal into a value that already has a populated Headers map and Body
	// to exercise the clear()/capacity-reuse branches.
	out := response{Headers: map[string][]string{"stale": {"value"}}, Body: make([]byte, 0, 64)}
	left, err := out.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Equal(t, v.Headers, out.Headers)
	require.Equal(t, v.Body, out.Body)
	require.Equal(t, v.Replaced, out.Replaced)
	require.Equal(t, v.Fingerprint, out.Fingerprint)
	require.Equal(t, v.StatusCode, out.StatusCode)
}

func Test_response_EncodeDecode_Populated(t *testing.T) {
	t.Parallel()
	v := populatedResponse()

	var buf bytes.Buffer
	w := msgp.NewWriter(&buf)
	require.NoError(t, v.EncodeMsg(w))
	require.NoError(t, w.Flush())

	// Decode into a value with a pre-existing Headers map to hit the clear() branch.
	out := response{Headers: map[string][]string{"stale": {"x"}}}
	r := msgp.NewReader(&buf)
	require.NoError(t, out.DecodeMsg(r))

	require.Equal(t, v.Headers, out.Headers)
	require.Equal(t, v.Body, out.Body)
	require.Equal(t, v.Replaced, out.Replaced)
	require.Equal(t, v.Fingerprint, out.Fingerprint)
	require.Equal(t, v.StatusCode, out.StatusCode)
}

// Test_response_UnmarshalMsg_UnknownField verifies the default/skip branch of
// both UnmarshalMsg and DecodeMsg when an unrecognized map key is present.
func Test_response_UnmarshalMsg_UnknownField(t *testing.T) {
	t.Parallel()
	// Build a map with one known field ("sc") and one unknown field ("zz").
	var raw []byte
	raw = msgp.AppendMapHeader(raw, 2)
	raw = msgp.AppendString(raw, "zz")
	raw = msgp.AppendString(raw, "ignored")
	raw = msgp.AppendString(raw, "sc")
	raw = msgp.AppendInt(raw, 418)

	var out response
	left, err := out.UnmarshalMsg(raw)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Equal(t, 418, out.StatusCode)

	// Same for the streaming decoder.
	var dec response
	r := msgp.NewReader(bytes.NewReader(raw))
	require.NoError(t, dec.DecodeMsg(r))
	require.Equal(t, 418, dec.StatusCode)
}

// Test_response_Decode_Truncated feeds every truncated prefix of a valid
// encoding to UnmarshalMsg and DecodeMsg, exercising the error-return branch of
// each individual read in the generated code.
func Test_response_Decode_Truncated(t *testing.T) {
	t.Parallel()
	v0 := populatedResponse()
	full, err := v0.MarshalMsg(nil)
	require.NoError(t, err)

	for i := range len(full) {
		prefix := full[:i]

		var out response
		_, uerr := out.UnmarshalMsg(prefix)
		require.Error(t, uerr, "UnmarshalMsg should fail on prefix len %d", i)

		var dec response
		r := msgp.NewReader(bytes.NewReader(prefix))
		require.Error(t, dec.DecodeMsg(r), "DecodeMsg should fail on prefix len %d", i)
	}
}

// Test_response_decode_FalseCounts pins that an entry cannot make the decoder allocate for elements it does not hold.
// Sequential: testing.AllocsPerRun panics in a parallel test.
func Test_response_decode_FalseCounts(t *testing.T) {
	const claimed = 1 << 20
	headers := func() []byte { return msgp.AppendString(msgp.AppendMapHeader(nil, 1), "hs") }
	oneHeader := msgp.AppendString(msgp.AppendMapHeader(headers(), 1), "X-Tag")
	for name, entry := range map[string][]byte{
		"names":               msgp.AppendMapHeader(headers(), claimed),
		"lines of one header": msgp.AppendArrayHeader(oneHeader, claimed),
		"replaced names":      msgp.AppendArrayHeader(msgp.AppendString(msgp.AppendMapHeader(nil, 1), "rp"), claimed),
	} {
		var out response
		var err error
		require.Zero(t, testing.AllocsPerRun(10, func() { err = out.decode(entry) }), name)
		require.ErrorIs(t, err, msgp.ErrShortBytes, name)
	}
}

// Test_response_decode_WrappedCount pins that a header count of 1<<31 or more is refused on a 32-bit build too, where
// msgp.Skip wraps twice that count around and takes the entry to end early, before the false count of "Y".
func Test_response_decode_WrappedCount(t *testing.T) {
	t.Parallel()
	entry := msgp.AppendMapHeader(msgp.AppendString(msgp.AppendMapHeader(nil, 1), "hs"), 1<<31+1)
	entry = msgp.AppendArrayHeader(msgp.AppendString(entry, "X"), 0)
	entry = msgp.AppendArrayHeader(msgp.AppendString(entry, "Y"), math.MaxUint32)
	require.Error(t, new(response).decode(entry))
}

func Test_response_decode_TrailingBytes(t *testing.T) {
	t.Parallel()
	v := populatedResponse()
	entry, err := v.MarshalMsg(nil)
	require.NoError(t, err)
	require.NoError(t, new(response).decode(entry))
	require.ErrorIs(t, new(response).decode(append(entry, 0)), errTrailingBytes)
}

// Test_response_EncodeMsg_WriterErrors drives the error-return branches of
// EncodeMsg by failing the underlying writer at every byte offset.
func Test_response_EncodeMsg_WriterErrors(t *testing.T) {
	t.Parallel()
	v0 := populatedResponse()
	full, err := v0.MarshalMsg(nil)
	require.NoError(t, err)

	// A writer that accepts fewer than the full encoding's bytes must always
	// surface an error (either mid-encode or on Flush), so assert per budget
	// rather than once overall.
	for budget := range len(full) {
		v := populatedResponse()
		w := msgp.NewWriterSize(&errBudgetWriter{n: budget}, 8)
		encErr := v.EncodeMsg(w)
		if encErr == nil {
			encErr = w.Flush()
		}
		require.Error(t, encErr, "expected writer failure for budget %d", budget)
	}
}

// Test_response_OmitsEmptyFingerprint pins that a response stored without a fingerprint is encoded as before the
// field existed, with three fields and no fp, and one stored with it carries the field.
func Test_response_OmitsEmptyFingerprint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		fingerprint []byte
		fields      uint32
	}{
		{name: "without fingerprint", fields: 3},
		{name: "with fingerprint", fingerprint: bytes.Repeat([]byte{0xab}, 32), fields: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bts, err := (&response{Body: []byte("ok"), StatusCode: 200, Fingerprint: tc.fingerprint}).MarshalMsg(nil)
			require.NoError(t, err)
			fields, _, err := msgp.ReadMapHeaderBytes(bts)
			require.NoError(t, err)
			require.Equal(t, tc.fields, fields)
		})
	}
}
