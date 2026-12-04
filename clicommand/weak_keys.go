package clicommand

import (
	"fmt"

	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
)

// warnIfSigningKeyWeakened warns when a pipeline signing key uses an algorithm,
// or for RSA a key size, that recent advances in cryptanalysis may have
// significantly weakened.
func warnIfSigningKeyWeakened(l logger.Logger, key signature.Key) {
	if desc := keyWeakness(key); desc != "" {
		l.Warnf("The signing key %s uses %s. We recommend moving to an %s key.", keyName(key), desc, jwa.MLDSA87())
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
		if desc := keyWeakness(key); desc != "" {
			l.Warnf("The job verification key %s uses %s. While the agent trusts it, signatures forged for it will be accepted. We recommend moving to an %s key, and removing this one once your pipelines are re-signed.", keyName(key), desc, jwa.MLDSA87())
		}
	}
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

	return describeWeakness(alg, jwkutil.KeyWeakness(alg, raw))
}

// describeWeakness finishes a warning such as `The signing key "x" uses ...`,
// or returns "" if the key isn't weakened.
func describeWeakness(alg jwa.KeyAlgorithm, weakness jwkutil.Weakness) string {
	switch weakness {
	case jwkutil.Weakened256BitCurve:
		return fmt.Sprintf("%s, whose 256-bit elliptic curve recent advances in cryptanalysis may have significantly weakened", alg)

	case jwkutil.WeakenedSmallRSAKey:
		return fmt.Sprintf("%s with an RSA key smaller than %d bits, which is below the recommended minimum", alg, jwkutil.MinRSAKeyBits)

	default:
		return ""
	}
}

// keyName describes key in a log message, by its key ID if it has one.
func keyName(key signature.Key) string {
	switch key := key.(type) {
	case jwk.Key:
		if kid, ok := key.KeyID(); ok {
			return fmt.Sprintf("%q", kid)
		}

	case interface{ KeyID() string }:
		return fmt.Sprintf("%q", key.KeyID())
	}

	return "(no key ID)"
}
