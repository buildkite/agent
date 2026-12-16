package clicommand

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"

	gcpsigner "github.com/buildkite/agent/v4/internal/cryptosigner/gcp"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
)

// fakeKMSKey stands in for a KMS signer, which is a crypto.Signer that knows
// its JWS algorithm and key ID.
type fakeKMSKey struct {
	crypto.Signer
	alg jwa.KeyAlgorithm
}

func (k fakeKMSKey) Algorithm() (jwa.KeyAlgorithm, bool) { return k.alg, true }
func (fakeKMSKey) KeyID() string                         { return "kms-key" }

func TestWarnIfVerificationKeysWeakened(t *testing.T) {
	t.Parallel()

	newJWK := func(id string, alg jwa.SignatureAlgorithm) jwk.Key {
		t.Helper()
		_, pub, err := jwkutil.NewKeyPair(id, alg)
		if err != nil {
			t.Fatalf("jwkutil.NewKeyPair(%q, %v) error = %v", id, alg, err)
		}
		key, _ := pub.Key(0)
		return key
	}

	// NewKeyPair no longer generates 2048-bit RSA keys, but existing
	// keysets can still contain them.
	rsa2048, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oldRSA, err := jwk.Import[jwk.Key](&rsa2048.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldRSA.Set(jwk.AlgorithmKey, jwa.PS512()); err != nil {
		t.Fatal(err)
	}
	if err := oldRSA.Set(jwk.KeyIDKey, "old-rsa"); err != nil {
		t.Fatal(err)
	}

	set := jwk.NewSet()
	for _, key := range []jwk.Key{
		newJWK("old-eddsa", jwa.EdDSA()),
		oldRSA,
		newJWK("new-rsa", jwa.PS512()),
		newJWK("new-ec", jwa.ES512()),
		newJWK("new-mldsa", jwa.MLDSA87()),
	} {
		if err := set.AddKey(key); err != nil {
			t.Fatal(err)
		}
	}

	l := logger.NewBuffer()
	warnIfVerificationKeysWeakened(l, set)

	got := strings.Join(l.Messages, "\n")
	for _, kid := range []string{"old-eddsa", "old-rsa"} {
		if !strings.Contains(got, `"`+kid+`"`) {
			t.Errorf("warnings = %q, want a warning about %q", got, kid)
		}
	}
	for _, kid := range []string{"new-rsa", "new-ec", "new-mldsa"} {
		if strings.Contains(got, `"`+kid+`"`) {
			t.Errorf("warnings = %q, want no warning about %q", got, kid)
		}
	}

	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	l = logger.NewBuffer()
	warnIfVerificationKeysWeakened(l, fakeKMSKey{Signer: p256, alg: jwa.ES256()})
	if len(l.Messages) != 1 || !strings.Contains(l.Messages[0], `"kms-key" (ES256) uses a 256-bit elliptic curve`) {
		t.Errorf("warnings for a P-256 KMS key = %q, want one about it", l.Messages)
	}

	l = logger.NewBuffer()
	warnIfVerificationKeysWeakened(l, nil)
	if len(l.Messages) != 0 {
		t.Errorf("warnings with no verification keys = %q, want none", l.Messages)
	}
}

func TestRecommendedKey(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		key  signature.Key
		want string
	}{
		{name: "AWS KMS or other signer", key: fakeKMSKey{alg: jwa.ES256()}, want: "an ES512 (P-521) key"},
		{name: "GCP KMS", key: &gcpsigner.KMS{}, want: "an ES384 (P-384) key, the strongest elliptic curve GCP KMS offers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := recommendedKey(tc.key); got != tc.want {
				t.Errorf("recommendedKey() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWarnIfUploadSigningKeyWeakened(t *testing.T) {
	t.Parallel()

	priv, _, err := jwkutil.NewKeyPair("old-eddsa", jwa.EdDSA())
	if err != nil {
		t.Fatal(err)
	}
	key, _ := priv.Key(0)

	l := logger.NewBuffer()
	warnIfUploadSigningKeyWeakened(l, key, nil)
	if len(l.Messages) != 1 || !strings.Contains(l.Messages[0], `"old-eddsa" (EdDSA) uses a 256-bit elliptic curve`) || !strings.Contains(l.Messages[0], "--disable-warnings-for weakened-signing-key") {
		t.Errorf("warnings = %q, want one about the key that says how to disable it", l.Messages)
	}

	l = logger.NewBuffer()
	warnIfUploadSigningKeyWeakened(l, key, []string{"other-warning", "weakened-signing-key"})
	if len(l.Messages) != 0 {
		t.Errorf("warnings with weakened-signing-key disabled = %q, want none", l.Messages)
	}
}
