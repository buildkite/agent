package awssigner_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	awssigner "github.com/buildkite/agent/v3/internal/cryptosigner/aws"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
)

func TestKMSSignsVerifiableSteps(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		keySpec, signingAlg string
		curve               elliptic.Curve
		want                string
	}{
		{"ECC_NIST_P256", "ECDSA_SHA_256", elliptic.P256(), "ES256"},
		{"ECC_NIST_P384", "ECDSA_SHA_384", elliptic.P384(), "ES384"},
		{"ECC_NIST_P521", "ECDSA_SHA_512", elliptic.P521(), "ES512"},
	} {
		t.Run(tc.keySpec, func(t *testing.T) {
			client := fakeKMS(t, tc.curve, tc.keySpec, tc.signingAlg)
			signer, err := awssigner.NewKMS(client, "alias/builds")
			if err != nil {
				t.Fatal(err)
			}

			step := &pipeline.CommandStep{Command: "echo hello"}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{step}, signer, "repo"); err != nil {
				t.Fatal(err)
			}

			if step.Signature.Algorithm != tc.want {
				t.Errorf("signature algorithm = %q, want %q", step.Signature.Algorithm, tc.want)
			}

			if err := signature.VerifyStep(t.Context(), step, signer, "repo"); err != nil {
				t.Fatalf("VerifyStep() error = %v, want success", err)
			}

			step.Command = "echo changed"
			if err := signature.VerifyStep(t.Context(), step, signer, "repo"); err == nil {
				t.Error("VerifyStep() accepted a modified command")
			}
		})
	}
}

func fakeKMS(t *testing.T, curve elliptic.Curve, keySpec, signingAlg string) *kms.Client {
	t.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch r.Header.Get("X-Amz-Target") {
		case "TrentService.GetPublicKey":
			response = kms.GetPublicKeyOutput{KeyUsage: "SIGN_VERIFY", KeySpec: types.KeySpec(keySpec), PublicKey: der}
		case "TrentService.Sign":
			var req kms.SignInput
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || string(req.SigningAlgorithm) != signingAlg || req.MessageType != types.MessageTypeDigest {
				http.Error(w, "unexpected signing request", http.StatusBadRequest)
				return
			}

			sig, err := ecdsa.SignASN1(rand.Reader, priv, req.Message)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			response = kms.SignOutput{Signature: sig}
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
