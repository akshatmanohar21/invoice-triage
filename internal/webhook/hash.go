package webhook

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// PayloadHash is the sha256 of the canonical JSON of body: keys sorted, no
// whitespace, numbers kept exactly as written. The webhook and the seed both
// use it, so a seeded event is a genuine replay.
func PayloadHash(body []byte) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		v = string(body) // not JSON; hash the raw text so it is still stable
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf) // maps marshal with sorted keys
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	return hex.EncodeToString(sum[:])
}
