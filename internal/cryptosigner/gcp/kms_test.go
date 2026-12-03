package gcpsigner

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"strings"
	"testing"

	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestNewKMS_InvalidKeyResourceName(t *testing.T) {
	ctx := t.Context()

	_, err := NewKMS(ctx, "")
	if err != ErrInvalidKeyResourceName {
		t.Errorf("NewKMS(ctx, \"\") error = %v, want %v", err, ErrInvalidKeyResourceName)
	}
}

func TestKMS_ComputeDigest_UnsupportedAlgorithm(t *testing.T) {
	k := &KMS{
		hashAlg: crypto.MD5, // Unsupported
	}

	_, err := k.ComputeDigest([]byte("test data"))
	if !errors.Is(err, ErrUnsupportedHashAlg) {
		t.Errorf("k.ComputeDigest([]byte(\"test data\")) error = %v, want %v", err, ErrUnsupportedHashAlg)
	}
}

func TestKMS_Close(t *testing.T) {
	k := &KMS{
		client: nil,
	}

	// Should not panic with nil client
	err := k.Close()
	if err != nil {
		t.Errorf("k.Close() error = %v, want nil", err)
	}
}

// TestKMS_Algorithm tests that the Algorithm method returns the correct JWA algorithm
func TestKMS_Algorithm(t *testing.T) {
	k := &KMS{
		jwaAlg: jwa.ES256(),
	}

	alg, has := k.Algorithm()
	if !has {
		t.Error("(*KMS).Algorithm() = (_, false), want (_, true)")
	}
	if alg != jwa.ES256() {
		t.Errorf("(*KMS).Algorithm() = %v, want %v", alg, jwa.ES256())
	}
}

func TestKMSSignsVerifiableSteps(t *testing.T) {
	const keyName = "projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
	newECDSA := func() (crypto.Signer, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }
	newMLDSA := func(params mldsa.Parameters) func() (crypto.Signer, error) {
		return func() (crypto.Signer, error) { return mldsa.GenerateKey(params) }
	}

	for _, tc := range []struct {
		alg    kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm
		newKey func() (crypto.Signer, error)
		want   jwa.SignatureAlgorithm
	}{
		{kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256, newECDSA, jwa.ES256()},
		{kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_65, newMLDSA(mldsa.MLDSA65()), jwa.MLDSA65()},
		{kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_87, newMLDSA(mldsa.MLDSA87()), jwa.MLDSA87()},
	} {
		t.Run(tc.alg.String(), func(t *testing.T) {
			priv, err := tc.newKey()
			if err != nil {
				t.Fatal(err)
			}
			signer, err := NewKMS(t.Context(), keyName, fakeKMS(t, priv, tc.alg)...)
			if err != nil {
				t.Fatalf("NewKMS() error = %v", err)
			}
			t.Cleanup(func() { _ = signer.Close() })

			step := &pipeline.CommandStep{Command: strings.Repeat("echo hello\n", 500)}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{step}, signer, "repo"); err != nil {
				t.Fatalf("SignSteps() error = %v", err)
			}
			if step.Signature.Algorithm != tc.want.String() {
				t.Errorf("signature algorithm = %q, want %q", step.Signature.Algorithm, tc.want)
			}

			// The signature has no kid, so verify with the key's public half
			// as fetched from KMS.
			if err := signature.VerifyStep(t.Context(), step, signer, "repo"); err != nil {
				t.Errorf("VerifyStep() error = %v, want success", err)
			}

			step.Command = "echo tampered"
			if err := signature.VerifyStep(t.Context(), step, signer, "repo"); err == nil {
				t.Errorf("VerifyStep() on a tampered step = nil, want an error")
			}
		})
	}
}

// fakeKMSServer holds priv as a key version with the given algorithm. Like GCP
// KMS, it signs ML-DSA keys' raw data and ECDSA keys' digests, and only returns
// public keys when asked for a format.
type fakeKMSServer struct {
	kmspb.UnimplementedKeyManagementServiceServer
	priv crypto.Signer
	alg  kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm
	pem  []byte
}

func (f *fakeKMSServer) GetPublicKey(_ context.Context, req *kmspb.GetPublicKeyRequest) (*kmspb.PublicKey, error) {
	if req.PublicKeyFormat != kmspb.PublicKey_PEM {
		return nil, status.Errorf(codes.InvalidArgument, "unexpected public key format %v", req.PublicKeyFormat)
	}
	return &kmspb.PublicKey{
		Algorithm:       f.alg,
		PublicKeyFormat: req.PublicKeyFormat,
		PublicKey:       &kmspb.ChecksummedData{Data: f.pem},
	}, nil
}

func (f *fakeKMSServer) AsymmetricSign(_ context.Context, req *kmspb.AsymmetricSignRequest) (*kmspb.AsymmetricSignResponse, error) {
	var sig []byte
	var err error
	resp := &kmspb.AsymmetricSignResponse{}
	switch priv := f.priv.(type) {
	case *ecdsa.PrivateKey:
		sig, err = ecdsa.SignASN1(rand.Reader, priv, req.GetDigest().GetSha256())
		resp.VerifiedDigestCrc32C = int64(crc32c(req.GetDigest().GetSha256())) == req.GetDigestCrc32C().GetValue()
	case *mldsa.PrivateKey:
		if req.Digest != nil {
			return nil, status.Error(codes.InvalidArgument, "ML-DSA keys sign data, not digests")
		}
		sig, err = priv.Sign(nil, req.Data, nil)
		resp.VerifiedDataCrc32C = int64(crc32c(req.Data)) == req.GetDataCrc32C().GetValue()
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	resp.Signature, resp.SignatureCrc32C = sig, wrapperspb.Int64(int64(crc32c(sig)))
	return resp, nil
}

// fakeKMS starts a fakeKMSServer and returns client options that connect to it.
func fakeKMS(t *testing.T, priv crypto.Signer, alg kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm) []option.ClientOption {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	kmspb.RegisterKeyManagementServiceServer(server, &fakeKMSServer{
		priv: priv,
		alg:  alg,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
	})
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	return []option.ClientOption{
		option.WithEndpoint(lis.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

// Example of how to mock GCP KMS client for integration tests
// This test is skipped by default as it requires a real GCP KMS key
func TestNewKMS_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test")
	}

	// This would require:
	// 1. A GCP project with KMS enabled
	// 2. A signing key created in KMS
	// 3. Proper authentication (GOOGLE_APPLICATION_CREDENTIALS)

	t.Skip("Integration test requires GCP KMS setup")
}
