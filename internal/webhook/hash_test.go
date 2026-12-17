package webhook

import "testing"

func TestPayloadHashIgnoresKeyOrderAndWhitespace(t *testing.T) {
	a := PayloadHash([]byte(`{"b": 1, "a": {"y": 2.50, "x": "<ok>"}}`))
	b := PayloadHash([]byte("{\"a\":{\"x\":\"<ok>\",\"y\":2.50},\"b\":1}"))
	if a != b {
		t.Errorf("canonical form should match: %s vs %s", a, b)
	}
	if c := PayloadHash([]byte(`{"a":{"x":"<ok>","y":2.5},"b":1}`)); c == a {
		t.Errorf("2.5 and 2.50 are different payloads as written")
	}
	if len(a) != 64 {
		t.Errorf("want hex sha256, got %q", a)
	}
}
