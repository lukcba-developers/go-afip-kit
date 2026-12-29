// Package wsaa implements the AFIP WSAA (Web Service de Autenticacion y Autorizacion)
// client for obtaining access tokens via CMS/PKCS#7 signed login tickets.
package wsaa

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
	"github.com/lukcba-developers/go-afip-kit/cert"
	"github.com/lukcba-developers/go-afip-kit/soap"
	"go.mozilla.org/pkcs7"
)

const (
	homoURL = "https://wsaahomo.afip.gov.ar/ws/services/LoginCms"
	prodURL = "https://wsaa.afip.gov.ar/ws/services/LoginCms"

	wsaaNamespace = "http://wsaa.view.sua.dvadac.desein.afip.gov"
)

// Client communicates with WSAA to obtain access tokens.
//
// The TRA is signed with SHA-256. The WSAA technical spec still documents
// SHA1+RSA, so if LoginCms answers cms.sign.invalid ("firma inválida o
// algoritmo no soportado") the login is retried once with SHA-1. The client
// keeps using SHA-1 for that environment only if WSAA accepts that signature: a
// login that fails with both digests has a bad signature and must not downgrade
// the other certificates. Once WSAA accepted SHA-256 there is no fallback.
type Client struct {
	soap     *soap.Client
	baseURL  string          // overrides the WSAA URL; only set by tests
	accepted [2]atomic.Int32 // digest accepted by WSAA (digest*), per envIndex
}

// Values of Client.accepted.
const (
	digestUnknown int32 = iota
	digestSHA256
	digestSHA1
)

func envIndex(production bool) int {
	if production {
		return 1
	}
	return 0
}

// NewClient creates a WSAA client.
func NewClient(opts ...soap.Option) *Client {
	return &Client{
		soap: soap.NewClient(opts...),
	}
}

// Authenticate obtains a TokenAcceso from WSAA by signing a TRA with the
// provided certificate and private key.
//
// The service parameter identifies the target web service (e.g. "wsfe" for WSFEv1).
// Set production=true to use the production WSAA endpoint.
//
// A key that does not belong to the certificate fails with
// cert.ErrClaveNoCorresponde without calling WSAA.
func (c *Client) Authenticate(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, service string, production bool) (*TokenAcceso, error) {
	if err := checkKeyPair(cert, key); err != nil {
		return nil, &afipkit.ErrWSAAAuth{Err: err}
	}
	accepted := &c.accepted[envIndex(production)]
	if accepted.Load() != digestSHA1 {
		token, err := c.login(ctx, cert, key, service, production, pkcs7.OIDDigestAlgorithmSHA256)
		if signatureAccepted(err) {
			accepted.Store(digestSHA256)
		}
		if !IsSignatureInvalid(err) || accepted.Load() == digestSHA256 {
			return token, err
		}
	}
	token, err := c.login(ctx, cert, key, service, production, pkcs7.OIDDigestAlgorithmSHA1)
	if signatureAccepted(err) {
		accepted.Store(digestSHA1)
	}
	return token, err
}

// signatureAccepted reports whether a LoginCms result proves that WSAA verified
// the signature: it succeeded, or failed with a coe.* fault, which WSAA answers
// after that check.
func signatureAccepted(err error) bool {
	return err == nil || IsAlreadyAuthenticated(err) || IsNotAuthorized(err)
}

// checkKeyPair verifies that key is the private key of cert.
func checkKeyPair(x509Cert *x509.Certificate, key *rsa.PrivateKey) error {
	if x509Cert == nil {
		return ErrNilCertificate
	}
	if key == nil {
		return errors.New("wsaa: clave privada nil")
	}
	pub, ok := x509Cert.PublicKey.(*rsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return cert.ErrClaveNoCorresponde
	}
	return nil
}

// SignatureDigest returns the digest used to sign the TRA: "SHA-256", or
// "SHA-1" if WSAA, in either environment, rejected SHA-256 and accepted SHA-1.
// It is "SHA-256" from the start, before any login: to know what WSAA actually
// accepted use ConfirmedSignatureDigest.
func (c *Client) SignatureDigest() string {
	for i := range c.accepted {
		if c.accepted[i].Load() == digestSHA1 {
			return "SHA-1"
		}
	}
	return "SHA-256"
}

// ConfirmedSignatureDigest returns the digest ("SHA-256" or "SHA-1") of a TRA
// whose signature WSAA verified in that environment, or "" if no login of this
// process got that far.
func (c *Client) ConfirmedSignatureDigest(production bool) string {
	switch c.accepted[envIndex(production)].Load() {
	case digestSHA256:
		return "SHA-256"
	case digestSHA1:
		return "SHA-1"
	default:
		return ""
	}
}

// lastUniqueID is the last TRA uniqueId issued by this process.
var lastUniqueID atomic.Uint32

// nextUniqueID returns a TRA uniqueId. The loginTicketRequest schema declares
// it xs:unsignedInt (32 bits): a larger value makes WSAA answer xml.bad. It is
// the Unix time in seconds (valid until 2106), bumped when needed so two TRAs
// of the same process never share it (e.g. the SHA-1 retry in the same second).
func nextUniqueID(now time.Time) uint32 {
	for {
		last := lastUniqueID.Load()
		id := uint32(now.Unix()) //nolint:gosec // G115: fits in 32 bits until 2106
		if id <= last {
			id = last + 1
		}
		if lastUniqueID.CompareAndSwap(last, id) {
			return id
		}
	}
}

// buildTRA returns the TRA XML (with its XML declaration, which WSAA requires)
// following loginTicketRequest.xsd: header (uniqueId, generationTime,
// expirationTime) and service.
func buildTRA(now time.Time, service string) ([]byte, error) {
	tra := loginTicketRequest{
		Version: "1.0",
		Header: traHeader{
			UniqueID:       nextUniqueID(now),
			GenerationTime: now.Add(-10 * time.Minute).Format(time.RFC3339),
			ExpirationTime: now.Add(10 * time.Minute).Format(time.RFC3339),
		},
		Service: service,
	}
	traXML, err := xml.Marshal(tra)
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), traXML...), nil
}

// login signs a fresh TRA with the given digest and calls LoginCms.
func (c *Client) login(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, service string, production bool, digest asn1.ObjectIdentifier) (*TokenAcceso, error) {
	// 1. Generate TRA (Ticket de Requerimiento de Acceso)
	traXML, err := buildTRA(time.Now(), service)
	if err != nil {
		return nil, &afipkit.ErrWSAAAuth{Err: fmt.Errorf("marshal TRA: %w", err)}
	}

	// 2. Sign TRA with CMS/PKCS#7
	cms, err := signCMS(traXML, cert, key, digest)
	if err != nil {
		return nil, &afipkit.ErrWSAAAuth{Err: fmt.Errorf("sign CMS: %w", err)}
	}
	cmsBase64 := base64.StdEncoding.EncodeToString(cms)

	// 3. Call LoginCms via SOAP
	url := homoURL
	if production {
		url = prodURL
	}
	if c.baseURL != "" {
		url = c.baseURL
	}

	req := loginCmsRequest{
		XMLNS: wsaaNamespace,
		In0:   cmsBase64,
	}

	var resp loginCmsResponse
	if err := c.soap.Call(ctx, url, "", &req, &resp); err != nil {
		return nil, &afipkit.ErrWSAAAuth{Err: fmt.Errorf("LoginCms: %w", err)}
	}

	// 4. Parse the TA (Ticket de Acceso) from the response string
	token, err := parseLoginTicketResponseXML(resp.LoginCmsReturn)
	if err != nil {
		return nil, &afipkit.ErrWSAAAuth{Err: fmt.Errorf("parse TA: %w", err)}
	}

	return token, nil
}

// parseLoginTicketResponseXML parses the XML string returned inside loginCmsReturn.
func parseLoginTicketResponseXML(xmlStr string) (*TokenAcceso, error) {
	var ta loginTicketResponse
	if err := xml.Unmarshal([]byte(xmlStr), &ta); err != nil {
		return nil, fmt.Errorf("unmarshal TA: %w", err)
	}

	token, sign := strings.TrimSpace(ta.Credentials.Token), strings.TrimSpace(ta.Credentials.Sign)
	if token == "" || sign == "" {
		return nil, errors.New("TA sin token o sin sign")
	}

	expiration, err := time.Parse(time.RFC3339, ta.Header.ExpirationTime)
	if err != nil {
		return nil, fmt.Errorf("parse expiration time: %w", err)
	}

	return &TokenAcceso{
		Token:      token,
		Sign:       sign,
		Expiration: expiration,
	}, nil
}
