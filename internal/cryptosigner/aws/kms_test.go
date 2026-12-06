package awssigner_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	awssigner "github.com/buildkite/agent/v4/internal/cryptosigner/aws"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jws"
)

func TestKMSSignedStepKeyID(t *testing.T) {
	const (
		id       = "1234abcd-12ab-34cd-56ef-1234567890ab"
		arn      = "arn:aws:kms:us-east-1:111122223333:key/" + id
		otherARN = "arn:aws:kms:us-east-1:111122223333:key/abcdef12-1234-abcd-5678-abcd12345678"
	)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, input, signingARN string }{
		{"key ID", id, arn},
		{"alias", "alias/builds", arn},
		{"alias moved before signing", "alias/builds", otherARN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer, err := awssigner.NewKMS(fakeKMS(t, priv, "ECC_NIST_P256", "ECDSA_SHA_256", tc.input, arn, tc.signingARN), tc.input)
			if err != nil {
				t.Fatal(err)
			}
			step := &pipeline.CommandStep{Command: "echo hello"}
			err = signature.SignSteps(t.Context(), pipeline.Steps{step}, signer, "repo")
			if tc.signingARN != arn {
				if err == nil || step.Signature != nil {
					t.Errorf("alias moved: got signature %v, error %v; want no signature and an error", step.Signature, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			msg, err := jws.ParseString(step.Signature.Value)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := msg.Signatures()[0].ProtectedHeaders().KeyID(); got != arn {
				t.Errorf("protected kid = %q, want %q", got, arn)
			}
		})
	}
}

func TestKMSSignsVerifiableSteps(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	newECDSA := func(curve elliptic.Curve) func() (crypto.Signer, error) {
		return func() (crypto.Signer, error) { return ecdsa.GenerateKey(curve, rand.Reader) }
	}
	newMLDSA := func(params mldsa.Parameters) func() (crypto.Signer, error) {
		return func() (crypto.Signer, error) { return mldsa.GenerateKey(params) }
	}

	for _, tc := range []struct {
		keySpec, signingAlg string
		newKey              func() (crypto.Signer, error)
		want                jwa.SignatureAlgorithm
	}{
		{"ECC_NIST_P256", "ECDSA_SHA_256", newECDSA(elliptic.P256()), jwa.ES256()},
		{"ECC_NIST_P384", "ECDSA_SHA_384", newECDSA(elliptic.P384()), jwa.ES384()},
		{"ECC_NIST_P521", "ECDSA_SHA_512", newECDSA(elliptic.P521()), jwa.ES512()},
		{"ML_DSA_65", "ML_DSA_SHAKE_256", newMLDSA(mldsa.MLDSA65()), jwa.MLDSA65()},
		{"ML_DSA_87", "ML_DSA_SHAKE_256", newMLDSA(mldsa.MLDSA87()), jwa.MLDSA87()},
	} {
		t.Run(tc.keySpec, func(t *testing.T) {
			priv, err := tc.newKey()
			if err != nil {
				t.Fatal(err)
			}
			signer, err := awssigner.NewKMS(fakeKMS(t, priv, tc.keySpec, tc.signingAlg, arn, arn, arn), arn)
			if err != nil {
				t.Fatal(err)
			}
			// Bigger than the 4096 bytes KMS accepts as a raw ML-DSA message.
			step := &pipeline.CommandStep{Command: strings.Repeat("echo hello\n", 500)}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{step}, signer, "repo"); err != nil {
				t.Fatal(err)
			}
			if step.Signature.Algorithm != tc.want.String() {
				t.Errorf("signature algorithm = %q, want %q", step.Signature.Algorithm, tc.want)
			}

			pub, err := jwk.Import[jwk.Key](priv.Public())
			if err != nil {
				t.Fatal(err)
			}
			if err := pub.Set(jwk.AlgorithmKey, tc.want); err != nil {
				t.Fatal(err)
			}
			if err := pub.Set(jwk.KeyIDKey, arn); err != nil {
				t.Fatal(err)
			}
			set := jwk.NewSet()
			if err := set.AddKey(pub); err != nil {
				t.Fatal(err)
			}
			if err := signature.VerifyStep(t.Context(), step, set, "repo"); err != nil {
				t.Errorf("VerifyStep(public JWKS) error = %v, want success", err)
			}
			if err := signature.VerifyStep(t.Context(), step, signer, "repo"); err != nil {
				t.Errorf("VerifyStep(KMS signer) error = %v, want success", err)
			}
		})
	}
}

// fakeKMS returns a KMS client backed by a server that holds priv under the
// given key spec. It only accepts requests for keyRef, only signs with
// signingAlg, digests or ML-DSA μ values, and reports keyARN from GetPublicKey
// and signingARN from Sign.
func fakeKMS(t *testing.T, priv crypto.Signer, keySpec, signingAlg, keyRef, keyARN, signingARN string) *kms.Client {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			KeyID            string
			Message          []byte
			MessageType      string
			SigningAlgorithm string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.KeyID != keyRef {
			http.Error(w, "expected configured key ID or alias", http.StatusBadRequest)
			return
		}
		var response any
		switch r.Header.Get("X-Amz-Target") {
		case "TrentService.GetPublicKey":
			response = kms.GetPublicKeyOutput{KeyId: aws.String(keyARN), KeyUsage: "SIGN_VERIFY", KeySpec: types.KeySpec(keySpec), PublicKey: der}
		case "TrentService.Sign":
			if req.SigningAlgorithm != signingAlg {
				http.Error(w, "unexpected signing algorithm "+req.SigningAlgorithm, http.StatusBadRequest)
				return
			}
			var sig []byte
			var err error
			switch priv := priv.(type) {
			case *ecdsa.PrivateKey:
				sig, err = ecdsa.SignASN1(rand.Reader, priv, req.Message)
			case *mldsa.PrivateKey:
				// Like KMS, only accept a μ value, not a raw message.
				if req.MessageType != "EXTERNAL_MU" {
					http.Error(w, "unexpected message type "+req.MessageType, http.StatusBadRequest)
					return
				}
				sig, err = priv.Sign(nil, req.Message, crypto.MLDSAMu)
			}
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			response = kms.SignOutput{KeyId: aws.String(signingARN), Signature: sig}
		default:
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	return kms.New(kms.Options{
		Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL),
	})
}
