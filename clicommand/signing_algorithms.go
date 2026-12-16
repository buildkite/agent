package clicommand

import (
	"fmt"
	"slices"

	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
)

// keygenAlgorithms are the algorithms `tool keygen` generates keys for: every
// algorithm go-pipeline supports, except ML-DSA (see checkSigningKey).
var keygenAlgorithms = slices.DeleteFunc(slices.Clone(jwkutil.ValidSigningAlgorithms), isMLDSA)

// checkSigningKey returns an error if key is an ML-DSA key, which the agent
// doesn't sign pipelines with yet.
//
// ML-DSA signatures are 4.4 to 6.2 KB of base64 per step, compared with a few
// hundred bytes for the classical algorithms, and Buildkite can't store
// signatures that large efficiently yet. Once it can, remove this and
// keygenAlgorithms. Verification still accepts ML-DSA keys, so agents that
// already trust them keep working when signing is enabled.
func checkSigningKey(key signature.Key) error {
	alg, _ := key.Algorithm()
	if sigAlg, ok := alg.(jwa.SignatureAlgorithm); ok && isMLDSA(sigAlg) {
		return fmt.Errorf("signing pipelines with %s keys isn't supported yet", alg)
	}

	return nil
}

func isMLDSA(alg jwa.SignatureAlgorithm) bool {
	return slices.Contains(jwkutil.ValidAKPAlgorithms, alg)
}
