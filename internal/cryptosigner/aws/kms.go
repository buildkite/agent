package awssigner

import (
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/sha3"
	"crypto/x509"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/lestrrat-go/jwx/v4/jwa"
)

var (
	ErrInvalidKeyAlgorithm = fmt.Errorf("invalid key algorithm")
	ErrInvalidKeyID        = fmt.Errorf("invalid key ID")
)

// KMS is a crypto.Signer that uses an AWS KMS key for signing.
type KMS struct {
	alg      types.SigningAlgorithmSpec
	jwaAlg   jwa.KeyAlgorithm
	client   *kms.Client
	keyRef   string           // Configured identifier (possibly an alias) used for AWS requests.
	keyARN   string           // Resolved key ARN used for the protected JWS kid.
	mldsaPub *mldsa.PublicKey // For ML-DSA keys, the public key used to compute μ.
}

// NewKMS creates a new ECDSA object. This object isnot complete by itself -- it
// needs is setup with the algorithm name to use (see
// https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/kms/types#SigningAlgorithmSpec),
// a key ID to use while the AWS SDK makes network
// requests.

// NewKMS creates a new crypto signer which uses AWS KMS to sign data. The keys signing algorithm spec
// dictates the type of signature that will be generated (see
// https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/kms/types#SigningAlgorithmSpec),

// The key ID is the unique identifier of the KMS key or key alias.
func NewKMS(client *kms.Client, kmsKeyID string) (*KMS, error) {
	if kmsKeyID == "" {
		return nil, ErrInvalidKeyID
	}

	keyDesc, err := client.GetPublicKey(context.Background(), &kms.GetPublicKeyInput{KeyId: aws.String(kmsKeyID)})
	if err != nil {
		return nil, fmt.Errorf("failed to describe key %q: %w", kmsKeyID, err)
	}
	keyARN := aws.ToString(keyDesc.KeyId)
	if keyARN == "" {
		return nil, fmt.Errorf("KMS GetPublicKey returned no key ARN for %q", kmsKeyID)
	}

	// the key must be a sign/verify key see https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/kms/types#KeyUsageType
	if keyDesc.KeyUsage != types.KeyUsageTypeSignVerify {
		return nil, fmt.Errorf("invalid key usage. expected SIGN_VERIFY, got %q", keyDesc.KeyUsage)
	}

	// Using the matching KMS keyset as per the following table, we select the
	// appropriate jwa.KeyAlgorithm see https://datatracker.ietf.org/doc/html/rfc7518#section-3.1
	// and https://docs.aws.amazon.com/kms/latest/developerguide/asymmetric-key-specs.html
	//
	// | "alg" Param Value | Digital Signature Algorithm   | KMS KeySpec   |
	// | ----------------- | ----------------------------- | ------------- |
	// | ES256             | ECDSA using P-256 and SHA-256 | ECC_NIST_P256 |
	// | ES384             | ECDSA using P-384 and SHA-384 | ECC_NIST_P384 |
	// | ES512             | ECDSA using P-521 and SHA-512 | ECC_NIST_P521 |
	// | ML-DSA-65         | ML-DSA-65 (FIPS 204)          | ML_DSA_65     |
	// | ML-DSA-87         | ML-DSA-87 (FIPS 204)          | ML_DSA_87     |
	//
	// ML_DSA_44 isn't supported, because it only targets NIST security level 2.
	// RSA keys aren't supported, because an RSA key spec doesn't determine
	// which of its several signing algorithms to use.
	signer := &KMS{client: client, keyRef: kmsKeyID, keyARN: keyARN}
	switch keyDesc.KeySpec {
	case types.KeySpecEccNistP256:
		signer.jwaAlg, signer.alg = jwa.ES256(), types.SigningAlgorithmSpecEcdsaSha256
	case types.KeySpecEccNistP384:
		signer.jwaAlg, signer.alg = jwa.ES384(), types.SigningAlgorithmSpecEcdsaSha384
	case types.KeySpecEccNistP521:
		signer.jwaAlg, signer.alg = jwa.ES512(), types.SigningAlgorithmSpecEcdsaSha512
	case types.KeySpecMlDsa65, types.KeySpecMlDsa87:
		signer.alg = types.SigningAlgorithmSpecMlDsaShake256
		signer.jwaAlg = jwa.MLDSA65()
		if keyDesc.KeySpec == types.KeySpecMlDsa87 {
			signer.jwaAlg = jwa.MLDSA87()
		}

		pub, err := x509.ParsePKIXPublicKey(keyDesc.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("failed to parse ML-DSA public key: %w", err)
		}
		mldsaPub, ok := pub.(*mldsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("expected an ML-DSA public key for key spec %q, got %T", keyDesc.KeySpec, pub)
		}
		signer.mldsaPub = mldsaPub
	default:
		return nil, fmt.Errorf("unsupported key spec: %q, supported key specs are %q", keyDesc.KeySpec,
			[]types.KeySpec{types.KeySpecEccNistP256, types.KeySpecEccNistP384, types.KeySpecEccNistP521, types.KeySpecMlDsa65, types.KeySpecMlDsa87})
	}

	return signer, nil
}

// Sign generates a signature from the given digest, or for ML-DSA keys, from
// the given message.
func (sv *KMS) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if sv.alg == "" {
		return nil, fmt.Errorf("aws.KMS.Sign() requires the types.SigningAlgorithmSpec")
	}
	if sv.keyRef == "" {
		return nil, fmt.Errorf("aws.KMS.Sign() requires the KMS key ID")
	}

	input := kms.SignInput{
		KeyId:            aws.String(sv.keyRef),
		Message:          digest,
		MessageType:      types.MessageTypeDigest,
		SigningAlgorithm: sv.alg,
	}
	if sv.mldsaPub != nil {
		// KMS only accepts raw ML-DSA messages up to 4096 bytes, so send the
		// message representative μ instead, which KMS signs as if it had been
		// given the whole message.
		input.Message, input.MessageType = mldsaMu(sv.mldsaPub, digest), types.MessageTypeExternalMu
	}
	signed, err := sv.client.Sign(context.Background(), &input)
	if err != nil {
		return nil, fmt.Errorf("failed to sign via KMS: %w", err)
	}
	if arn := aws.ToString(signed.KeyId); arn != sv.keyARN {
		return nil, fmt.Errorf("KMS signed with key %q, expected %q for %q", arn, sv.keyARN, sv.keyRef)
	}

	return signed.Signature, nil
}

// mldsaMu computes the ML-DSA message representative μ for message with an
// empty context, as defined in FIPS 204 Algorithm 7: SHAKE256(tr || 0 || 0 ||
// message), where tr is the 64-byte SHAKE256 hash of the public key.
//
// We compute μ ourselves because Go's standard library doesn't expose it:
// crypto/mldsa can sign a μ (crypto.MLDSAMu) but not compute one, and its own
// implementation (computeMessageHash in crypto/internal/fips140/mldsa) is
// unexported. TestMLDSAMuMatchesStdlib checks that this stays in step with it.
// Replace this with the standard library's version if one is ever exported.
func mldsaMu(pub *mldsa.PublicKey, message []byte) []byte {
	h := sha3.NewSHAKE256()
	h.Write(sha3.SumSHAKE256(pub.Bytes(), 64))
	h.Write([]byte{0, 0}) // Pure ML-DSA domain separator, then a zero-length context.
	h.Write(message)
	mu := make([]byte, 64)
	h.Read(mu)
	return mu
}

// KeyID returns the resolved key ARN for use as the JWS key ID.
func (sv *KMS) KeyID() string { return sv.keyARN }

// Public returns the corresponding public key.
//
// NOTE: Because the crypto.Signer API does not allow for an error to be returned,
// the return value from this function cannot describe what kind of error
// occurred.
func (sv *KMS) Public() crypto.PublicKey {
	pubkey, _ := sv.GetPublicKey()
	return pubkey
}

// GetPublicKey is an escape hatch for those cases where the user needs
// to debug what went wrong during the GetPublicKey operation.
func (sv *KMS) GetPublicKey() (crypto.PublicKey, error) {
	if sv.keyRef == "" {
		return nil, fmt.Errorf("aws.KMS.Sign() requires the key ID")
	}

	input := kms.GetPublicKeyInput{
		KeyId: aws.String(sv.keyRef),
	}

	output, err := sv.client.GetPublicKey(context.Background(), &input)
	if err != nil {
		return nil, fmt.Errorf("failed to get public key from KMS: %w", err)
	}

	if output.KeyUsage != types.KeyUsageTypeSignVerify {
		return nil, fmt.Errorf("invalid key usage. expected SIGN_VERIFY, got %q", output.KeyUsage)
	}

	key, err := x509.ParsePKIXPublicKey(output.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to parse key: %w", err)
	}

	return key, nil
}

// Algorithm returns the equivalent of the KMS key's signing algorithm as a JWA key algorithm.
func (sv *KMS) Algorithm() (jwa.KeyAlgorithm, bool) {
	return sv.jwaAlg, true
}
