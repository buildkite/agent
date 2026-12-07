package clicommand

import (
	"fmt"

	gcpsigner "github.com/buildkite/agent/v4/internal/cryptosigner/gcp"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
)

// warnIfSigningKeyWeakened warns when a pipeline signing key uses an algorithm,
// or for RSA a key size, that recent advances in cryptanalysis may have
// weakened.
func warnIfSigningKeyWeakened(l logger.Logger, key signature.Key) {
	if reason := keyWeakness(key); reason != "" {
		l.Warnf("The signing key %s %s, so we recommend moving to %s.", keyName(key), reason, recommendedKey(key))
	}
}

// warnIfVerificationKeysWeakened warns about each weakened key the agent will
// trust when verifying jobs. keys is a jwk.Set, a KMS signer, or nil.
//
// What protects jobs is which keys the agent trusts, not which algorithm
// pipelines happen to be signed with: while a weakened key is trusted, a
// signature forged for it will be accepted.
func warnIfVerificationKeysWeakened(l logger.Logger, keys any) {
	var trusted []signature.Key
	switch keys := keys.(type) {
	case jwk.Set:
		for i := range keys.Len() {
			key, _ := keys.Key(i)
			trusted = append(trusted, key)
		}

	case signature.Key:
		trusted = append(trusted, keys)
	}

	for _, key := range trusted {
		if reason := keyWeakness(key); reason != "" {
			l.Warnf("The job verification key %s %s, so we recommend moving to %s, then removing this one from the agent's keyset once your pipelines are re-signed.", keyName(key), reason, recommendedKey(key))
		}
	}
}

// recommendedKey names the key we recommend replacing a weakened key with:
// ES512 (P-521), the strongest classical algorithm the agent signs with, or
// ES384 (P-384) for GCP KMS keys, because GCP KMS doesn't offer P-521.
func recommendedKey(key signature.Key) string {
	alg := fmt.Sprintf("an %s (P-521) key", jwa.ES512())
	if _, ok := key.(*gcpsigner.KMS); ok {
		alg = fmt.Sprintf("an %s (P-384) key, the strongest elliptic curve GCP KMS offers", jwa.ES384())
	}

	return alg
}

// keyWeakness describes how key is weakened, according to
// jwkutil.KeyWeakness, or returns "" if it isn't.
func keyWeakness(key signature.Key) string {
	alg, ok := key.Algorithm()
	if !ok {
		return ""
	}

	// jwkutil.KeyWeakness needs the raw key to read RSA key sizes. KMS
	// signers are crypto.Signers, which it reads directly.
	var raw any = key
	if k, ok := key.(jwk.Key); ok {
		raw, _ = jwk.Export[any](k)
	}

	return describeWeakness(jwkutil.KeyWeakness(alg, raw))
}

// describeWeakness says why a key is weakened, continuing a warning such as
// `The signing key "x" (EdDSA) ...`, or returns "" if the key isn't weakened.
// Callers finish the warning with ", so we recommend ...".
func describeWeakness(weakness jwkutil.Weakness) string {
	switch weakness {
	case jwkutil.Weakened256BitCurve:
		return "uses a 256-bit elliptic curve. Recent advances in cryptanalysis may have weakened these curves"

	case jwkutil.WeakenedSmallRSAKey:
		return fmt.Sprintf("is an RSA key smaller than %d bits, which is below the recommended minimum", jwkutil.MinRSAKeyBits)

	default:
		return ""
	}
}

// keyName names key in a log message by its key ID, if it has one, and its
// algorithm, such as `"my-key" (EdDSA)`.
func keyName(key signature.Key) string {
	var kid string
	switch key := key.(type) {
	case jwk.Key:
		kid, _ = key.KeyID()

	case interface{ KeyID() string }:
		kid = key.KeyID()
	}

	alg, _ := key.Algorithm()
	if kid == "" {
		return fmt.Sprintf("(%s)", alg)
	}

	return fmt.Sprintf("%q (%s)", kid, alg)
}
