package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ptudor/navlistener/internal/authority"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/renewal"
)

// Start early for field units, and proportionally for short-lived credentials.
func renewalDue(now time.Time, cert *x509.Certificate) bool {
	window := min(365*24*time.Hour, cert.NotAfter.Sub(cert.NotBefore)/3)
	return !now.Before(cert.NotAfter.Add(-window))
}

type Renewal struct {
	EarliestExpiry time.Time `json:"earliest_leaf_expiry"`
	KeySHA256      string    `json:"public_key_sha256,omitempty"`
	ID             string    `json:"id"`
	Observer       string    `json:"observer_id"`
	Enrollment     string    `json:"enrollment_id"`
	State          string    `json:"state"`
	RequestedBy    string    `json:"requested_by"`
	ApprovedBy     string    `json:"approved_by,omitempty"`
	Changed        time.Time `json:"changed_at"`
	CSR            string    `json:"csr_pem,omitempty"`
	Confirmed      string    `json:"confirmed_fingerprint,omitempty"`
}

type RenewalAction struct {
	Observer  string `json:"observer_id,omitempty"`
	ID        string `json:"id,omitempty"`
	Primary   string `json:"certificate_pem,omitempty"`
	Alternate string `json:"alternate_certificate_pem,omitempty"`
}

const renewalColumns = `r.id,e.observer_id,r.enrollment_id,r.state,r.requested_by,r.approved_by,r.changed_at,r.csr_pem,r.confirmed_fingerprint,least(e.certificate_expires,e.alternate_certificate_expires)`

func scanRenewal(row pgx.Row) (Renewal, error) {
	var j Renewal
	err := row.Scan(&j.ID, &j.Observer, &j.Enrollment, &j.State, &j.RequestedBy, &j.ApprovedBy, &j.Changed, &j.CSR, &j.Confirmed, &j.EarliestExpiry)
	if err == nil && j.CSR != "" {
		csr, parseErr := parseCredentialCSR(Request{ObserverID: j.Observer, CSRPEM: j.CSR})
		if parseErr != nil {
			return j, parseErr
		}
		j.KeySHA256 = authority.Fingerprint(csr.RawSubjectPublicKeyInfo)
	}
	return j, err
}

func (s *Service) RenewalQueue(ctx context.Context) ([]Renewal, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+renewalColumns+` FROM navl_renewals r JOIN navl_enrollments e ON e.id=r.enrollment_id
 WHERE e.active AND r.state NOT IN ('installed','canceled') ORDER BY r.created_at,r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Renewal{}
	for rows.Next() {
		j, err := scanRenewal(rows)
		if err != nil {
			return nil, err
		}
		j.CSR = ""
		items = append(items, j)
	}
	return items, rows.Err()
}

type ExpiringObserver struct {
	Observer    string    `json:"observer_id"`
	Earliest    time.Time `json:"earliest_leaf_expiry"`
	Last        time.Time `json:"last_leaf_expiry"`
	BothExpired bool      `json:"all_credentials_expired"`
}

// ExpiringObservers also covers stations that have not connected to poll.
func (s *Service) ExpiringObservers(ctx context.Context) ([]ExpiringObserver, error) {
	now := s.now()
	rows, err := s.DB.Query(ctx, `SELECT observer_id,certificate_pem,alternate_certificate_pem,
    least(certificate_expires,alternate_certificate_expires),greatest(certificate_expires,alternate_certificate_expires)
    FROM navl_enrollments WHERE active AND credential_tier='hardware_mtls'
    AND least(certificate_expires,alternate_certificate_expires)<=$1 ORDER BY 4,observer_id`, now.Add(365*24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []ExpiringObserver{}
	for rows.Next() {
		var entry ExpiringObserver
		var primary, alternate string
		if err := rows.Scan(&entry.Observer, &primary, &alternate, &entry.Earliest, &entry.Last); err != nil {
			return nil, err
		}
		due, err := pairDue(now, primary, alternate)
		if err != nil {
			return nil, err
		}
		if due {
			entry.BothExpired = !now.Before(entry.Last)
			result = append(result, entry)
		}
	}
	return result, rows.Err()
}

func pairDue(now time.Time, primary, alternate string) (bool, error) {
	for _, value := range []string{primary, alternate} {
		if value == "" {
			continue
		}
		cert, err := parseLeaf(value)
		if err != nil {
			return false, err
		}
		if renewalDue(now, cert) {
			return true, nil
		}
	}
	return false, nil
}

type renewalEnrollment struct {
	id, observer, operational, manufacturer, primary, alternate string
}

func lockRenewable(ctx context.Context, tx pgx.Tx, observer string) (renewalEnrollment, error) {
	var e renewalEnrollment
	err := tx.QueryRow(ctx, `SELECT e.id,e.observer_id,e.operational_authority_id,COALESCE(e.manufacturer_authority_id,''),
 e.certificate_pem,e.alternate_certificate_pem FROM navl_enrollments e
 JOIN navlistener_observer_authorization_v3 a ON a.enrollment_id=e.id
 WHERE e.observer_id=$1 AND e.credential_tier='hardware_mtls' FOR UPDATE OF e`, observer).
		Scan(&e.id, &e.observer, &e.operational, &e.manufacturer, &e.primary, &e.alternate)
	if errors.Is(err, pgx.ErrNoRows) {
		err = invalid("an active hardware mTLS enrollment is required")
	}
	return e, err
}

func parseLeaf(value string) (*x509.Certificate, error) {
	block, tail := pem.Decode([]byte(value))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(tail)) != 0 {
		return nil, invalid("invalid leaf PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}

func latestRenewal(ctx context.Context, tx pgx.Tx, enrollment string) (Renewal, error) {
	return scanRenewal(tx.QueryRow(ctx, `SELECT `+renewalColumns+` FROM navl_renewals r JOIN navl_enrollments e ON e.id=r.enrollment_id WHERE e.id=$1 ORDER BY r.sequence DESC LIMIT 1`, enrollment))
}

func renewalEvent(ctx context.Context, tx pgx.Tx, j Renewal, actor, kind string, extra map[string]string) error {
	if extra == nil {
		extra = map[string]string{}
	}
	extra["renewal_id"] = j.ID
	detail, err := json.Marshal(extra)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO navl_service_events(observer_id,enrollment_id,kind,operator_id,detail) VALUES($1,$2,$3,$4,$5)`, j.Observer, j.Enrollment, "renewal_"+kind, actor, detail)
	return err
}

func startRenewal(ctx context.Context, tx pgx.Tx, e renewalEnrollment, actor string) (Renewal, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Renewal{}, err
	}
	id := hex.EncodeToString(raw[:])
	_, err := tx.Exec(ctx, `INSERT INTO navl_renewals(id,enrollment_id,state,requested_by) VALUES($1,$2,'requested',$3)`, id, e.id, actor)
	if err != nil {
		return Renewal{}, err
	}
	j, err := latestRenewal(ctx, tx, e.id)
	if err != nil {
		return j, err
	}
	return j, renewalEvent(ctx, tx, j, actor, "requested", nil)
}

func (s *Service) ManageRenewal(ctx context.Context, operator, action string, q RenewalAction) (Renewal, error) {
	var j Renewal
	if !identity.ValidScopeID(operator) || q.Observer == "" {
		return j, invalid("operator and observer are required")
	}
	if action != "publish" && (q.Primary != "" || q.Alternate != "") {
		return j, invalid("only publish accepts certificates")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return j, err
	}
	defer tx.Rollback(ctx)
	e, err := lockRenewable(ctx, tx, q.Observer)
	if err != nil {
		return j, err
	}
	j, err = latestRenewal(ctx, tx, e.id)
	empty := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !empty {
		return j, err
	}
	if action == "start" {
		if empty || j.State == "installed" || j.State == "canceled" {
			j, err = startRenewal(ctx, tx, e, operator)
		} else {
			err = nil
		}
	} else {
		if empty || (action != "status" && (!renewal.ValidID(q.ID) || j.ID != q.ID)) || (q.ID != "" && q.ID != j.ID) {
			return j, invalid("renewal ID does not match the current request")
		}
		switch action {
		case "status":
		case "approve":
			if j.State == "approved" {
				break
			}
			if j.State != "pending" {
				return j, invalid("a verified device CSR is required before approval")
			}
			_, err = tx.Exec(ctx, `UPDATE navl_renewals SET state='approved',approved_by=$2,changed_at=now() WHERE id=$1`, j.ID, operator)
			if err == nil {
				err = renewalEvent(ctx, tx, j, operator, "approved", nil)
			}
		case "cancel":
			if j.State == "canceled" {
				break
			}
			if j.State == "installed" || j.State == "offered" {
				return j, invalid("already published")
			}
			_, err = tx.Exec(ctx, `UPDATE navl_renewals SET state='canceled',changed_at=now() WHERE id=$1`, j.ID)
			if err == nil {
				err = renewalEvent(ctx, tx, j, operator, "canceled", nil)
			}
		case "publish":
			err = s.publishRenewal(ctx, tx, e, j, operator, q)
		default:
			return j, invalid("unknown renewal action")
		}
	}
	if err != nil {
		return j, err
	}
	j, err = latestRenewal(ctx, tx, e.id)
	if err != nil {
		return j, err
	}
	return j, tx.Commit(ctx)
}

func (s *Service) checkRenewalCSR(e renewalEnrollment, csrPEM string) error {
	if len(csrPEM) > renewal.MaxCSR {
		return invalid("CSR exceeds device limit")
	}
	csr, err := parseCredentialCSR(Request{CSRPEM: csrPEM, ObserverID: e.observer, ManufacturerAuthorityID: e.manufacturer})
	if err != nil {
		return err
	}
	old, err := parseLeaf(e.primary)
	if err != nil {
		return err
	}
	if !bytes.Equal(csr.RawSubjectPublicKeyInfo, old.RawSubjectPublicKeyInfo) {
		return invalid("CSR key differs from the enrolled GPS key")
	}
	return nil
}

func (s *Service) publishRenewal(ctx context.Context, tx pgx.Tx, e renewalEnrollment, j Renewal, operator string, q RenewalAction) error {
	if j.State == "offered" || j.State == "installed" {
		if q.Primary == e.primary && q.Alternate == e.alternate {
			return nil
		}
		return invalid("a different result was already published")
	}
	if j.State != "approved" {
		return invalid("approve this CSR before publishing")
	}
	if q.Primary == "" || (e.alternate != "" && q.Alternate == "") {
		return invalid("supply a fresh certificate for each enrolled credential")
	}
	if err := s.checkRenewalCSR(e, j.CSR); err != nil {
		return err
	}
	if err := s.Authorities.Allows(e.operational, e.manufacturer); err != nil {
		return invalid("%v", err)
	}
	req := Request{CSRPEM: j.CSR, ObserverID: e.observer, ManufacturerAuthorityID: e.manufacturer, OperationalAuthorityID: e.operational, CertificatePEM: q.Primary, AlternateCertificatePEM: q.Alternate}
	var c identity.ObserverContext
	var v Validated
	if err := s.validateCredentials(req, &c, &v); err != nil {
		return err
	}
	for _, value := range []string{q.Primary, q.Alternate} {
		if value == "" {
			continue
		}
		cert, err := parseLeaf(value)
		if err != nil {
			return err
		}
		if len(cert.Raw) > renewal.MaxDER {
			return invalid("issued leaf exceeds GPS storage limit")
		}
	}
	var reused bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM navl_enrollments WHERE id=$1
 AND (credential_fingerprint=ANY($2) OR NULLIF(alternate_credential_fingerprint,'')=ANY($2))
 UNION ALL SELECT 1 FROM navl_renewals WHERE enrollment_id=$1 AND
 (NULLIF(prior_fingerprint,'')=ANY($2) OR NULLIF(prior_alt_fingerprint,'')=ANY($2)))`, e.id, []string{c.CredentialFingerprint, c.AlternateCredentialFingerprint}).Scan(&reused)
	if err != nil {
		return err
	}
	if reused {
		return invalid("reissued leaves must be fresh")
	}
	_, err = tx.Exec(ctx, `UPDATE navl_renewals r SET state='offered',changed_at=now(),certificate_pem=$2,alternate_certificate_pem=$3,
 prior_expires=e.certificate_expires,prior_alt_expires=e.alternate_certificate_expires,
 prior_fingerprint=e.credential_fingerprint,prior_issuer=e.issuer_spki,prior_alt_fingerprint=e.alternate_credential_fingerprint,prior_alt_issuer=e.alternate_issuer_spki
 FROM navl_enrollments e WHERE r.id=$1 AND e.id=r.enrollment_id`, j.ID, q.Primary, q.Alternate)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE navl_enrollments SET certificate_pem=$2,certificate_expires=$3,issuer_spki=$4,credential_fingerprint=$5,
 alternate_certificate_pem=$6,alternate_certificate_expires=$7,alternate_issuer_spki=$8,alternate_credential_fingerprint=$9,
 snapshot=snapshot || jsonb_build_object('IssuerSPKI',$4::text,'CredentialFingerprint',$5::text,'AlternateIssuerSPKI',$8::text,'AlternateCredentialFingerprint',$9::text)
 WHERE id=$1`, e.id, q.Primary, v.CertificateExpires, c.IssuerSPKI, c.CredentialFingerprint, q.Alternate, v.AlternateCertificateExpires, c.AlternateIssuerSPKI, c.AlternateCredentialFingerprint)
	if err != nil {
		return err
	}
	if err = renewalEvent(ctx, tx, j, operator, "offered", map[string]string{"primary": c.CredentialFingerprint, "alternate": c.AlternateCredentialFingerprint}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "NOTIFY navlistener_authorization_changed")
	return err
}

func (s *Service) DeviceRenewal(ctx context.Context, q renewal.Request) (renewal.Reply, error) {
	var out renewal.Reply
	if len(q.Fingerprint) != 64 || len(q.Issuer) != 64 || !renewal.ValidID(q.Enrollment) {
		return out, nil
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	e, err := lockRenewable(ctx, tx, q.Observer)
	var invalidEnrollment invalidRequest
	if errors.As(err, &invalidEnrollment) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if e.id != q.Enrollment {
		return out, nil
	}
	// Only exact current or explicitly overlapping leaves may access the mailbox.
	// The collector independently verifies the peer's complete TLS chain and lifetime.
	var current, prior bool
	err = tx.QueryRow(ctx, `SELECT (e.credential_fingerprint=$2 AND e.issuer_spki=$3 AND e.certificate_expires>now()) OR
 COALESCE(e.alternate_credential_fingerprint=$2 AND e.alternate_issuer_spki=$3 AND e.alternate_certificate_expires>now(),false),
 EXISTS(SELECT 1 FROM navl_renewals r WHERE r.enrollment_id=e.id AND r.state='offered' AND
 ((r.prior_fingerprint=$2 AND r.prior_issuer=$3 AND r.prior_expires>now()) OR (r.prior_alt_fingerprint=$2 AND r.prior_alt_issuer=$3 AND r.prior_alt_expires>now())))
 FROM navl_enrollments e WHERE e.id=$1`, e.id, q.Fingerprint, q.Issuer).Scan(&current, &prior)
	if err != nil || !(current || prior) {
		return out, err
	}
	if q.Action == "match" {
		out.Allowed = true
		return out, nil
	}
	j, err := latestRenewal(ctx, tx, e.id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	switch q.Action {
	case "poll":
		if j.ID == "" || j.State == "installed" || j.State == "canceled" {
			if !current || (j.State == "canceled" && s.now().Sub(j.Changed) < 24*time.Hour) {
				return out, nil
			}
			due, err := pairDue(s.now(), e.primary, e.alternate)
			if err != nil {
				return out, err
			}
			if !due {
				return out, nil
			}
			j, err = startRenewal(ctx, tx, e, "gps")
			if err != nil {
				return out, err
			}
		}
		switch j.State {
		case "requested":
			out = renewal.Reply{ID: j.ID, Action: "csr"}
		case "offered":
			if current {
				_, err = tx.Exec(ctx, `UPDATE navl_renewals SET state='installed',confirmed_fingerprint=$2,changed_at=now() WHERE id=$1`, j.ID, q.Fingerprint)
				if err == nil {
					err = renewalEvent(ctx, tx, j, "gps", "installed", map[string]string{"fingerprint": q.Fingerprint})
				}
				if err == nil {
					_, err = tx.Exec(ctx, "NOTIFY navlistener_authorization_changed")
				}
			} else {
				var encoded []byte
				for _, pem := range []string{e.primary, e.alternate} {
					if pem == "" {
						continue
					}
					cert, err := parseLeaf(pem)
					if err != nil {
						return out, err
					}
					if len(encoded) > 0 {
						encoded = append(encoded, ' ')
					}
					encoded = base64.StdEncoding.AppendEncode(encoded, cert.Raw)
				}
				out = renewal.Reply{ID: j.ID, Action: "offer", Leaves: string(encoded)}
			}
		}
	case "csr":
		if j.State != "requested" || q.ID != j.ID || !current {
			return out, nil
		}
		if err = s.checkRenewalCSR(e, q.CSR); err != nil {
			return out, nil
		}
		_, err = tx.Exec(ctx, `UPDATE navl_renewals SET state='pending',csr_pem=$2,changed_at=now() WHERE id=$1`, j.ID, q.CSR)
		if err == nil {
			err = renewalEvent(ctx, tx, j, "gps", "submitted", map[string]string{"csr_sha256": authority.Fingerprint([]byte(q.CSR))})
		}
	default:
		return out, fmt.Errorf("unknown device renewal operation")
	}
	if err != nil {
		return renewal.Reply{}, err
	}
	return out, tx.Commit(ctx)
}
