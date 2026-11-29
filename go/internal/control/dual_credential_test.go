package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/authority"
	"github.com/ptudor/navlistener/internal/authorization"
	"github.com/ptudor/navlistener/internal/testauthority"
)

func dualRequest(t *testing.T) (bench, Request) {
	t.Helper()
	b := newBench(t)
	second, signer := b.ab.AddIssuer(t, "independent issuing")
	b.config.OperationalAuthorities[0] = b.ab.Config
	set, err := authority.New(b.config.OperationalAuthorities, map[string]bool{"ab": true, "cd": true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b.config.Set, b.service.Authorities = set, set
	r := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	primary, deviceKey, csr := b.ab.Leaf(t, r.ObserverID)
	alternate := testauthority.Cert(t, primary, second, &deviceKey.PublicKey, signer)
	encode := func(c *x509.Certificate) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	r.CSRPEM, r.CertificatePEM, r.AlternateCertificatePEM = csr, encode(primary), encode(alternate)
	return b, r
}

func TestDualCredentialValidation(t *testing.T) {
	b, r := dualRequest(t)
	v, err := b.service.Validate(r)
	if err != nil {
		t.Fatal(err)
	}
	c := v.Context
	if c.IssuerSPKI == c.AlternateIssuerSPKI || c.CredentialFingerprint == c.AlternateCredentialFingerprint ||
		!c.SelectCredential(c.AlternateIssuerSPKI, c.AlternateCredentialFingerprint) || !c.AuthorizationEqual(v.Context) ||
		c.SelectCredential(c.IssuerSPKI, c.AlternateCredentialFingerprint) {
		t.Fatal("independent leaf/issuer bindings lost")
	}
	leafBlock, _ := pem.Decode([]byte(r.CertificatePEM))
	original, err := x509.ParseCertificate(leafBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	reissue := func(issuer *testauthority.Pair) string {
		cert := testauthority.Cert(t, original, issuer.Issuers[0], original.PublicKey.(*ecdsa.PublicKey), issuer.IssuingKey)
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	}
	for name, leaves := range map[string][2]string{
		"duplicate leaf":                    {r.CertificatePEM, r.CertificatePEM},
		"alternate missing primary":         {"", r.AlternateCertificatePEM},
		"multiple objects in one field":     {r.CertificatePEM + r.AlternateCertificatePEM, ""},
		"other device key":                  {r.CertificatePEM, leaf(t, r, b.ab).CertificatePEM},
		"second leaf from same issuing key": {r.CertificatePEM, reissue(b.ab)},
		"issuer of another authority":       {r.CertificatePEM, reissue(b.cd)},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := r
			candidate.CertificatePEM, candidate.AlternateCertificatePEM = leaves[0], leaves[1]
			if _, err := b.service.Validate(candidate); err == nil {
				t.Fatal("invalid alternate admitted")
			}
		})
	}
}

func TestDualCredentialExpirationAndRevocation(t *testing.T) {
	db := testDatabase(t)
	b, r := dualRequest(t)
	ctx := context.Background()
	b.service.DB = db
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	id, token, err := b.service.Enroll(ctx, "bench", r)
	if err != nil || token == "" {
		t.Fatalf("enroll: %v", err)
	}
	v, err := b.service.Validate(r)
	if err != nil {
		t.Fatal(err)
	}
	// Re-run the schema with an existing dual enrollment, as on an upgrade.
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGOPTIONS", "-c search_path="+db.Config().ConnConfig.RuntimeParams["search_path"])
	provider, err := authorization.NewDatabase(ctx, os.Getenv("NAVLISTENER_CONTROL_TEST_DSN"), time.Second, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if err := provider.VerifyContracts(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	admitted, ok, err := provider.VerifyAuthorization(ctx, token, r.ObserverID, "ubx")
	if err != nil || !ok || admitted.EnrollmentID != id {
		t.Fatalf("token admission: %v, %v", ok, err)
	}
	check := func(primary, alternate string) {
		t.Helper()
		c, active, err := provider.ReconcileObserver(ctx, authority.Fingerprint([]byte(token)), r.ObserverID, "ubx")
		if err != nil || active != (primary != "") || c.CredentialFingerprint != primary || c.AlternateCredentialFingerprint != alternate {
			t.Fatalf("active=%v credentials=%s/%s, want %s/%s: %v", active, c.CredentialFingerprint, c.AlternateCredentialFingerprint, primary, alternate, err)
		}
	}
	first, second := v.Context.CredentialFingerprint, v.Context.AlternateCredentialFingerprint
	check(first, second)
	expire := func(primary, alternate bool) {
		t.Helper()
		_, err := db.Exec(ctx, `UPDATE navl_enrollments SET certificate_expires=now()+CASE WHEN $2 THEN -interval '1 day' ELSE interval '1 day' END, alternate_certificate_expires=now()+CASE WHEN $3 THEN -interval '1 day' ELSE interval '1 day' END WHERE id=$1`, id, primary, alternate)
		if err != nil {
			t.Fatal(err)
		}
	}
	expire(false, true)
	check(first, "")
	expire(true, false)
	check(second, "")
	expire(true, true)
	check("", "")
	expire(false, false)
	check(first, second)
	if err := b.service.Revoke(ctx, "bench", id); err != nil {
		t.Fatal(err)
	}
	check("", "")
}
