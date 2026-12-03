package agora

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"io"
	"strings"
	"testing"
)

// The expected value is the RTC vector from the Agora reference
// accesstoken2 tests (Test_AccessToken_Build_ServiceRtc). Go releases may
// frame the final deflate block differently, so compare the signed payloads.
func TestSubscriberTokenMatchesReferenceVector(t *testing.T) {
	token, err := tokenRequest{
		appID:       "970CA35de60c44645bbae8a215061b33",
		certificate: "5CFd2fd1755d40ecb72977518be15d3b",
		channel:     "7d72365eb983485397e3e3f9d460bdda",
		uid:         2882341273,
		issuedAt:    1111111,
		salt:        1,
		lifetime:    600,
	}.build()
	if err != nil {
		t.Fatal(err)
	}
	const want = "007eJxSYBBbsMMnKq7p9Hf/HcIX5kce9b518kCiQgSr5Zrp4X1Tu6UUGCzNDZwdjU1TUs0Mkk1MzExMk5ISUy0SjQxNDcwMk4yN3b8IMEQwMTAwMoAwBIL4CgzmKeZGxmamqUmWFsYmFqbGluapxqnGaZYpJmYGSSkpiVwMRhYWRsYmhkbmxoAAAAD//8JqJOM="
	if got, expected := tokenPayload(t, token), tokenPayload(t, want); !bytes.Equal(got, expected) {
		t.Fatalf("token payload = %x, want %x", got, expected)
	}
}

func tokenPayload(t *testing.T, token string) []byte {
	t.Helper()
	encoded, ok := strings.CutPrefix(token, tokenVersion)
	if !ok {
		t.Fatalf("token %q lacks version %s", token, tokenVersion)
	}
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestTokenRejectsMalformedCredentials(t *testing.T) {
	if _, err := (tokenRequest{appID: "short", certificate: "5CFd2fd1755d40ecb72977518be15d3b"}).build(); err == nil {
		t.Fatal("malformed App ID accepted")
	}
}
