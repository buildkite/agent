package clicommand

import (
	"fmt"
	"math/big"

	awssigner "github.com/buildkite/agent/v3/internal/cryptosigner/aws"
	gcpsigner "github.com/buildkite/agent/v3/internal/cryptosigner/gcp"
	"github.com/buildkite/agent/v3/logger"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
)

func warnIfVerificationKeysWeakened(l logger.Logger, keys any) {
	warn := func(key signature.Key) {
		if warning := keyWarning("job verification", key); warning != "" {
			l.Warnf("%s Remove the old key from the trusted set once you've re-signed your pipelines.", warning)
		}
	}

	switch keys := keys.(type) {
	case jwk.Set:
		for i := range keys.Len() {
			key, _ := keys.Key(i)
			warn(key)
		}
	case signature.Key:
		warn(keys)
	}
}

func signingKeyWarning(key signature.Key) string {
	return keyWarning("signing", key)
}

func keyWarning(use string, key signature.Key) string {
	alg, ok := key.Algorithm()
	if !ok {
		return ""
	}

	var reason string
	switch {
	case alg == jwa.EdDSA(), alg == jwa.ES256():
		reason = "uses a 256-bit elliptic curve"
	case smallRSAKey(key):
		reason = "uses fewer than the recommended 3072 RSA bits"
	default:
		return ""
	}

	name := fmt.Sprintf("(%s)", alg)
	replacement := "an ES512 (P-521) key"
	switch k := key.(type) {
	case jwk.Key:
		if id, ok := k.KeyID(); ok {
			name = fmt.Sprintf("%q %s", id, name)
		}
	case *gcpsigner.KMS:
		replacement = "an ES384 (P-384) key"
	case *awssigner.KMS:
		replacement = "a JWKS key generated with --alg ES512 (P-521)"
	}

	return fmt.Sprintf("The %s key %s %s. We recommend moving to %s.", use, name, reason, replacement)
}

func smallRSAKey(key signature.Key) bool {
	switch k := key.(type) {
	case interface{ N() ([]byte, bool) }: // Both public and private RSA JWKs expose the modulus.
		n, ok := k.N()
		return ok && new(big.Int).SetBytes(n).BitLen() < 3072
	case *gcpsigner.KMS:
		return k.UsesRSA2048()
	default:
		return false
	}
}
