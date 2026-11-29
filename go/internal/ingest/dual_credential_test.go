package ingest

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/authority"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/testauthority"
	"github.com/ptudor/navlistener/internal/wire"
)

// Both independent issuers sign the very same GPS key. A third otherwise valid
// leaf for that key must still be rejected by the active enrollment.
func TestPushMTLSTwoIndependentIssuersOneEnrollment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const station = "observer16"
	p := testauthority.New(t, "local", testManufacturerAuthority)
	second, signer := p.AddIssuer(t, "other issuing")
	registered, err := authority.New([]authority.Operational{p.Config}, map[string]bool{testManufacturerAuthority: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	first, key, _ := p.Leaf(t, station)
	alternate := testauthority.Cert(t, first, second, &key.PublicKey, signer)
	third := testauthority.Cert(t, first, p.Issuers[0], &key.PublicKey, p.IssuingKey)
	grant := identity.NewPrivateContext(station, identity.CredentialHardwareMTLS)
	grant.FeedGrants = []string{"ubx"}
	grant.IssuerSPKI, grant.CredentialFingerprint = authority.Fingerprint(p.Issuers[0].RawSubjectPublicKeyInfo), authority.Fingerprint(first.Raw)
	grant.AlternateIssuerSPKI, grant.AlternateCredentialFingerprint = authority.Fingerprint(second.RawSubjectPublicKeyInfo), authority.Fingerprint(alternate.Raw)
	grant.AttestationTier = identity.AttestationVerifiedV1Core
	grant.ManufacturerAuthorityID = testManufacturerAuthority
	grant.CoreSignerSPKI, grant.CoreAttestationFingerprint = grant.CredentialFingerprint, grant.CredentialFingerprint
	grant.HardwareProduct = 1
	auth := authenticatorFunc(func(_ context.Context, token, observer, feed string) (identity.ObserverContext, bool) {
		return grant, token == "same-token" && observer == station && feed == "ubx"
	})
	addr, out := startMTLSPushServer(t, ctx, auth, &mtlsPKI{pool: registered.ClientPool(), authorities: registered})
	for _, tc := range []struct {
		name   string
		der    []byte
		issuer string
	}{
		{"primary", first.Raw, grant.IssuerSPKI},
		{"alternate", alternate.Raw, grant.AlternateIssuerSPKI},
		{"unregistered leaf for same GPS key", third.Raw, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialPushWithCert(t, addr, tls.Certificate{Certificate: [][]byte{tc.der}, PrivateKey: key})
			defer conn.Close()
			if err := wire.WriteHello(conn, wire.HelloMsg{Token: "same-token", Station: station, Feed: "ubx", Session: "one-boot"}); err != nil {
				t.Fatal(err)
			}
			_, data, err := wire.ReadFrame(conn)
			if err != nil {
				t.Fatal(err)
			}
			w, err := parseWelcome(data)
			if err != nil || w.OK != (tc.issuer != "") {
				t.Fatalf("welcome=%+v err=%v", w, err)
			}
			if !w.OK {
				return
			}
			frame := sendData(t, conn, out, 1)
			if frame.Observer.IssuerSPKI != tc.issuer || frame.Observer.CredentialFingerprint != authority.Fingerprint(tc.der) ||
				frame.Observer.EnrollmentID != grant.EnrollmentID || frame.Observer.CredentialTier != identity.CredentialHardwareMTLS {
				t.Fatalf("wrong receipt identity: %+v", frame.Observer)
			}
		})
	}
}
