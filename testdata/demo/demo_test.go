package demo

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func BenchmarkVerifySignature(b *testing.B) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	payload := []byte("eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1c2VyXzQyIn0")
	sig := ed25519.Sign(priv, payload)
	tok := append(append([]byte{}, payload...), '.')
	tok = append(tok, []byte(base64.RawURLEncoding.EncodeToString(sig))...)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := VerifySignature(tok, pub, sig); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRouterMatch(b *testing.B) {
	path := "/api/v2/orgs/acme-corp/repos/gateway/pulls/418"
	var sink int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink += MatchRoute(path)
	}
	_ = sink
}
