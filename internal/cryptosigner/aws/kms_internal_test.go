package awssigner

import (
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"testing"
)

// TestMLDSAMuMatchesStdlib checks that mldsaMu computes the same μ as Go's
// standard library.
//
// AWS KMS signs ML-DSA keys' messages through μ (see Sign), and we have to
// compute μ ourselves because the standard library doesn't export its
// implementation. If ours drifted from FIPS 204 by even one bit, KMS would
// still happily sign it, but the signature would never verify, so every step
// signed with an AWS ML-DSA key would be rejected by the agents running it.
//
// The standard library can't tell us its μ directly, so this checks it the
// only way it can: sign our μ with crypto.MLDSAMu, then verify the signature
// against the original message with mldsa.Verify, which computes its own μ
// from that message. Verification only succeeds if the two μ values are
// identical.
func TestMLDSAMuMatchesStdlib(t *testing.T) {
	t.Parallel()

	// Cover the edges of the 4096-byte raw message limit that's why we use μ
	// at all, as well as an empty message and a typical large step.
	sizes := []int{0, 1, 64, 4095, 4096, 4097, 64 << 10}

	for _, params := range []mldsa.Parameters{mldsa.MLDSA65(), mldsa.MLDSA87()} {
		t.Run(params.String(), func(t *testing.T) {
			t.Parallel()

			key, err := mldsa.GenerateKey(params)
			if err != nil {
				t.Fatalf("mldsa.GenerateKey(%v) error = %v", params, err)
			}

			for _, size := range sizes {
				message := make([]byte, size)
				if _, err := rand.Read(message); err != nil {
					t.Fatalf("rand.Read() error = %v", err)
				}

				sig, err := key.Sign(nil, mldsaMu(key.PublicKey(), message), crypto.MLDSAMu)
				if err != nil {
					t.Fatalf("signing μ for a %d-byte message: %v", size, err)
				}

				if err := mldsa.Verify(key.PublicKey(), message, sig, nil); err != nil {
					t.Errorf("mldsa.Verify() for a %d-byte message = %v, want nil: mldsaMu doesn't match the standard library's μ", size, err)
				}
			}
		})
	}
}
