package control

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/ptudor/navlistener/internal/boardid"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ptudor/navlistener/internal/attestation"
	"github.com/ptudor/navlistener/internal/authorization"
	"github.com/ptudor/navlistener/internal/commissioning"
	"github.com/ptudor/navlistener/internal/identity"
)

func recommission(t *testing.T, r Request, key *ecdsa.PrivateKey, change func(*commissioning.Statement)) Request {
	t.Helper()
	b, err := hex.DecodeString(r.CommissioningRecord)
	if err != nil {
		t.Fatal(err)
	}
	record, err := commissioning.ParseRecord(b)
	if err != nil {
		t.Fatal(err)
	}
	s, err := record.Statement()
	if err != nil {
		t.Fatal(err)
	}
	change(&s)
	signer, err := commissioning.NewKeySigner(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err = commissioning.Sign(s, signer)
	if err != nil {
		t.Fatal(err)
	}
	r.CommissioningRecord = hex.EncodeToString(record[:])
	return r
}

// otherBoard creates a distinct synthetic hardware unit, never an identity alias.
func otherBoard(t *testing.T, r Request, key *ecdsa.PrivateKey, board, serial byte) Request {
	t.Helper()
	h := attestation.HardwareIdentity{Product: r.Product, BoardRevision: r.Revision}
	uid, err := boardid.Parse(r.BoardUIDKind, r.BoardUID)
	if err != nil {
		t.Fatal(err)
	}
	h.BoardUID = uid
	if err := decodeHex(r.ATECCSerial, h.ATECCSerial[:]); err != nil {
		t.Fatal(err)
	}
	h.BoardUID = uid
	h.BoardUID[10] = board
	h.ATECCSerial[8] = serial
	core, err := attestation.Sign(1, h, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.ObserverID = commissioning.ObserverID(h.BoardUID)
	r.BoardUID = h.BoardUID.Hex()
	r.ATECCSerial = hex.EncodeToString(h.ATECCSerial[:])
	r.CoreRecord = hex.EncodeToString(core[:])
	return recommission(t, r, key, func(s *commissioning.Statement) {
		s.BoardUID = h.BoardUID
		s.ATECCSerial = h.ATECCSerial
		s.Attestation = sha256.Sum256(core[:])
	})
}

func TestEnrollmentIdentityUniqueness(t *testing.T) {
	b := newBench(t)
	b.service.DB = testDatabase(t)
	ctx := context.Background()
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	base := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	// A model is repeatable; NULL RTC instances do not collide.
	for i := byte(1); i <= 2; i++ {
		r := otherBoard(t, base, b.ab.ManufacturerKeys[0], i, i)
		r = recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) {
			s.IdentityFlags = commissioning.IdentityRTCPresent
			s.RTCModel = commissioning.RTCModelDS3231
		})
		if _, _, err := b.service.Enroll(ctx, "operator", r); err != nil {
			t.Fatal(err)
		}
	}
	duplicateATECC := otherBoard(t, base, b.ab.ManufacturerKeys[0], 3, 1)
	if _, _, err := b.service.Enroll(ctx, "operator", duplicateATECC); err == nil {
		t.Fatal("duplicate ATECC accepted")
	}
	// The recorded RTC is history, not identity: an RTC moved to another board is
	// recorded on both.
	for i := byte(4); i <= 5; i++ {
		r := otherBoard(t, base, b.ab.ManufacturerKeys[0], i, i)
		r = recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) {
			s.IdentityFlags = 3
			s.RTCModel = commissioning.RTCModelMCP79412
			s.RTCEUI64 = [8]byte{0, 4, 0xa3, 4, 5, 6, 7, 8}
		})
		if _, _, err := b.service.Enroll(ctx, "operator", r); err != nil {
			t.Fatalf("recorded RTC %d: %v", i, err)
		}
	}
}

func TestServiceIdentityAndImmutableEvidence(t *testing.T) {
	b := newBench(t)
	b.service.DB = testDatabase(t)
	ctx := context.Background()
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	r := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	id, token, err := b.service.Enroll(ctx, "operator", r)
	if err != nil {
		t.Fatal(err)
	}
	// The actual collector SQL contract must resolve the new authority fields.
	dbConfig := b.service.DB.Config().ConnConfig.ConnString() + " search_path=" + b.service.DB.Config().ConnConfig.RuntimeParams["search_path"]
	provider, err := authorization.NewDatabase(ctx, dbConfig, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if err := provider.VerifyContracts(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	got, ok := provider.Authenticate(ctx, token, r.ObserverID, "ubx")
	if !ok || got.ManufacturerAuthorityID != "ab" || got.OperationalAuthorityID != "navlisten" || got.CoreSignerSPKI == "" {
		t.Fatalf("collector contract: %+v %v", got, ok)
	}
	firstCore, _ := hex.DecodeString(r.CoreRecord)
	firstCommission, _ := hex.DecodeString(r.CommissioningRecord)
	r.ReplaceEnrollmentID = id
	// Record an MCP79412, replace it, then switch to a model with no instance ID.
	for _, model := range []commissioning.RTCModel{commissioning.RTCModelMCP79412, commissioning.RTCModelMCP79412, commissioning.RTCModelDS3231} {
		r = recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) {
			s.Generation++
			s.IdentityFlags = commissioning.IdentityRTCPresent
			s.RTCModel = model
			s.RTCEUI64 = [8]byte{}
			if model == commissioning.RTCModelMCP79412 {
				s.IdentityFlags |= commissioning.IdentityRTCEUIRecorded
				s.RTCEUI64 = [8]byte{0, 4, 0xa3, 1, 2, 3, 4, byte(s.Generation)}
			}
		})
		next, _, err := b.service.Enroll(ctx, "operator", r)
		if err != nil {
			t.Fatal(err)
		}
		r.ReplaceEnrollmentID = next
	}
	var core, commission []byte
	if err := b.service.DB.QueryRow(ctx, `SELECT core_record,commissioning_record FROM navl_enrollments WHERE id=$1`, id).Scan(&core, &commission); err != nil || !bytes.Equal(core, firstCore) || !bytes.Equal(commission, firstCommission) {
		t.Fatal("old enrollment evidence changed", err)
	}
	var rtcAbsent bool
	if err := b.service.DB.QueryRow(ctx, `SELECT rtc_eui64 IS NULL FROM navl_devices WHERE observer_id=$1`, r.ObserverID).Scan(&rtcAbsent); err != nil || !rtcAbsent {
		t.Fatal("model-only RTC not null", err)
	}
	// Different bytes at the current generation cannot replace the record.
	bad := recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) { s.MCUMAC[5]++ })
	if _, _, err := b.service.Enroll(ctx, "operator", bad); err == nil {
		t.Fatal("reused generation accepted")
	}
	// Recommission a replaced MCU and revoke its previous credential atomically.
	r = recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) { s.Generation++; s.MCUMAC[5]++ })
	next, _, err := b.service.Enroll(ctx, "operator", r)
	if err != nil {
		t.Fatal(err)
	}
	r.ReplaceEnrollmentID = next
	if err := b.service.Revoke(ctx, "operator", next); err != nil {
		t.Fatal(err)
	}
	// A stopped/revoked station can be restored only by naming its last enrollment.
	next, _, err = b.service.Enroll(ctx, "operator", r)
	if err != nil {
		t.Fatal(err)
	}
	r.ReplaceEnrollmentID = next
	// ATECC replacement requires a new valid core, a higher generation and an
	// explicit service approval. Ordinary ownership/key changes cannot do this.
	h := attestation.HardwareIdentity{Product: r.Product, BoardRevision: r.Revision}
	uid, err := boardid.Parse(r.BoardUIDKind, r.BoardUID)
	if err != nil {
		t.Fatal(err)
	}
	h.BoardUID = uid
	if err := decodeHex(r.ATECCSerial, h.ATECCSerial[:]); err != nil {
		t.Fatal(err)
	}
	h.ATECCSerial[8]++
	newCore, err := attestation.Sign(1, h, b.ab.ManufacturerKeys[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	r.ATECCSerial = hex.EncodeToString(h.ATECCSerial[:])
	r.CoreRecord = hex.EncodeToString(newCore[:])
	r = recommission(t, r, b.ab.ManufacturerKeys[1], func(s *commissioning.Statement) {
		s.Generation++
		s.ATECCSerial = h.ATECCSerial
		s.Attestation = sha256.Sum256(newCore[:])
	})
	if _, _, err := b.service.Enroll(ctx, "operator", r); err == nil {
		t.Fatal("unapproved core replacement")
	}
	r.ServiceAction = "replace_atecc"
	r.ServiceApproval = "approved-service-1"
	if _, _, err := b.service.Enroll(ctx, "operator", r); err != nil {
		t.Fatal(err)
	}
}

// A lock changes the MCU proof and commissioning record. Both operational
// certificates still belong to the original secure element.
func TestOpenToTrustedServiceWithExistingLeaves(t *testing.T) {
	db := testDatabase(t)
	b, open := dualRequest(t)
	b.service.DB = db
	ctx := context.Background()
	h := &b.service.Manufacturers[0]
	h.RegistryKeys = []string{b.ab.RegistryPath}
	h.Registry = filepath.Join(t.TempDir(), "registry.json")
	signer, err := commissioning.NewKeySigner(b.ab.RegistryKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	installRegistry := func(r Request, seq uint64, profile string, generation uint32) {
		t.Helper()
		raw, err := hex.DecodeString(r.CommissioningRecord)
		if err != nil {
			t.Fatal(err)
		}
		reg := commissioning.Registry{
			ManufacturerAuthorityID: r.ManufacturerAuthorityID, Sequence: seq,
			IssuedAt: time.Now().UTC(), LedgerHead: fmt.Sprintf("%064x", seq),
			Boards: []commissioning.RegistryBoard{{
				BoardUIDKind: r.BoardUIDKind, BoardUID: r.BoardUID, ATECCSerial: r.ATECCSerial,
				Status: "active", Profile: profile, Generation: generation, Record: base64.StdEncoding.EncodeToString(raw),
			}},
		}
		data, err := commissioning.SignRegistry(reg, signer)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.Registry, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	installRegistry(open, 1, "open", 1)
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	first, oldToken, err := b.service.Enroll(ctx, "bench", open)
	if err != nil {
		t.Fatal(err)
	}
	original, err := b.service.Validate(open)
	if err != nil {
		t.Fatal(err)
	}
	locked := recommission(t, open, b.ab.ManufacturerKeys[0], func(s *commissioning.Statement) {
		s.Generation++
		s.Profile = commissioning.ProfileTrusted
		s.Security = commissioning.SecTrusted
		s.MCUKeyAlg = commissioning.MCUKeyRSA3072PSS
		s.MCUKeySHA256 = sha256.Sum256([]byte("test MCU public key"))
		s.SecureBootKeys = sha256.Sum256([]byte("test boot keys"))
	})
	locked.HardwareValidation = "bench-sealed-2"
	locked.ReplaceEnrollmentID = first
	if _, err := b.service.Validate(locked); err == nil {
		t.Fatal("accepted a generation ahead of the installed registry")
	}
	installRegistry(locked, 2, "trusted", 2)
	if _, err := b.service.Validate(open); err == nil {
		t.Fatal("accepted a superseded Open record")
	}
	next, newToken, err := b.service.Enroll(ctx, "bench", locked)
	if err != nil {
		t.Fatal(err)
	}
	if next == first || newToken == "" || newToken == oldToken {
		t.Fatal("service did not replace the enrollment and token")
	}
	t.Setenv("PGOPTIONS", "-c search_path="+db.Config().ConnConfig.RuntimeParams["search_path"])
	provider, err := authorization.NewDatabase(ctx, os.Getenv("NAVLISTENER_CONTROL_TEST_DSN"), time.Second, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if _, ok, err := provider.VerifyAuthorization(ctx, oldToken, open.ObserverID, "ubx"); err != nil || ok {
		t.Fatalf("old token accepted or lookup failed: %v", err)
	}
	got, ok, err := provider.VerifyAuthorization(ctx, newToken, locked.ObserverID, "ubx")
	if err != nil || !ok || got.EnrollmentID != next || got.CredentialTier != identity.CredentialHardwareMTLS ||
		got.CoreAttestationFingerprint != original.Context.CoreAttestationFingerprint ||
		got.CredentialFingerprint != original.Context.CredentialFingerprint ||
		got.AlternateCredentialFingerprint != original.Context.AlternateCredentialFingerprint {
		t.Fatalf("replacement lost the original hardware credentials: %v", err)
	}
	if got.HardwareTrust != identity.HardwareTrustNone || got.CommissioningFingerprint != "" {
		t.Fatal("enrollment supplied a trust verdict before collector session proof")
	}
}

func TestScopedRegistryStreamsAndDatabaseFloors(t *testing.T) {
	b := newBench(t)
	b.service.DB = testDatabase(t)
	ctx := context.Background()
	r := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	for i, p := range []struct {
		id   string
		key  *ecdsa.PrivateKey
		path string
	}{{"ab", b.ab.RegistryKey, b.ab.RegistryPath}, {"cd", b.cd.RegistryKey, b.cd.RegistryPath}} {
		h := &b.service.Manufacturers[i]
		h.RegistryKeys = []string{p.path}
		h.Registry = filepath.Join(t.TempDir(), "registry.json")
		seq := uint64(1)
		if i == 0 {
			seq = 90
		}
		reg := commissioning.Registry{ManufacturerAuthorityID: p.id, Sequence: seq, IssuedAt: time.Now().UTC(), LedgerHead: strings.Repeat("ab", 32)}
		if i == 0 {
			raw, _ := hex.DecodeString(r.CommissioningRecord)
			reg.Boards = []commissioning.RegistryBoard{{BoardUIDKind: r.BoardUIDKind, BoardUID: r.BoardUID, ATECCSerial: r.ATECCSerial, RTCModelID: 0, RTCEUI64: nil, Profile: "open", Generation: 1, Status: "active", Record: base64.StdEncoding.EncodeToString(raw)}}
		}
		signer, _ := commissioning.NewKeySigner(p.key, nil)
		data, err := commissioning.SignRegistry(reg, signer)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.Registry, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.service.Initialize(ctx, b.config); err != nil {
		t.Fatal(err)
	}
	id, _, err := b.service.Enroll(ctx, "operator", r)
	if err != nil {
		t.Fatal(err)
	}
	r.ReplaceEnrollmentID = id
	if _, err := b.service.DB.Exec(ctx, `UPDATE navl_registry_floors SET sequence=91 WHERE manufacturer_authority_id='ab'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.service.Enroll(ctx, "operator", r); err == nil {
		t.Fatal("persistent floor ignored")
	}
	// C/D's sequence 1 is independent of A/B's 91; software need not claim a
	// manufacturer. A different hardware identity exercises the second stream.
	cd := b.request(t, b.cd.ManufacturerKeys[0], b.cd.ManufacturerKeys[1])
	cd.OperationalAuthorityID = "customer"
	cd.ManufacturerAuthorityID = "cd"
	cd = otherBoard(t, cd, b.cd.ManufacturerKeys[0], 90, 90)
	if _, _, err := b.service.Enroll(ctx, "operator", cd); err != nil {
		t.Fatal("C/D inherited A/B floor", err)
	}
	abRegistry, err := os.ReadFile(b.service.Manufacturers[0].Registry)
	if err != nil {
		t.Fatal(err)
	}
	cdVerifier, err := b.service.Manufacturers[1].NewVerifier()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdVerifier.LoadRegistry(abRegistry); err == nil {
		t.Fatal("A/B registry accepted in C/D namespace")
	}
	// A C/D signature does not authorize a payload naming A/B either.
	wrong := commissioning.Registry{ManufacturerAuthorityID: "ab", Sequence: 100, IssuedAt: time.Now().UTC(), LedgerHead: strings.Repeat("ab", 32)}
	signer, _ := commissioning.NewKeySigner(b.cd.RegistryKey, nil)
	data, err := commissioning.SignRegistry(wrong, signer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdVerifier.LoadRegistry(data); err == nil {
		t.Fatal("payload authority selected its own namespace")
	}
}

func TestOperatorHTTPBoundary(t *testing.T) {
	b := newBench(t)
	token := strings.Repeat("a", 40)
	digest := sha256.Sum256([]byte(token))
	handler := b.service.Handler("operator", hex.EncodeToString(digest[:]))
	valid := Request{ObserverID: "software", OperationalAuthorityID: "customer", OrganizationID: "owner", CollectorInstanceID: "collector", FeedGrants: []string{"ubx"}}
	body, _ := json.Marshal(valid)
	for _, tt := range []struct {
		name, auth, path, body string
		status                 int
	}{
		{"unauthenticated", "", "/v1/enrollments/validate", string(body), http.StatusUnauthorized},
		{"valid", token, "/v1/enrollments/validate", string(body), http.StatusOK},
		{"duplicate", token, "/v1/enrollments/validate", `{"observer_id":"a","observer_id":"b"}`, http.StatusBadRequest},
		{"unknown field", token, "/v1/enrollments/validate", `{"hardware_trust":"trusted"}`, http.StatusBadRequest},
		{"publication policy", token, "/v1/enrollments/validate", `{"observer_id":"software","operational_authority_id":"customer","organization_id":"owner","collector_instance_id":"collector","feed_grants":["ubx"],"publication":{"aggregate_use":"public_attributed","station_metadata":"coarse","event_visibility":"private","raw_export":"deny","publish_signals":[{"gnss_id":0,"sig_id":0}],"policy_revision":"r1"}}`, http.StatusOK},
		{"field-name publication", token, "/v1/enrollments/validate", `{"observer_id":"software","operational_authority_id":"customer","organization_id":"owner","collector_instance_id":"collector","feed_grants":["ubx"],"publication":{"AggregateUse":"public_attributed"}}`, http.StatusBadRequest},
		{"oversize", token, "/v1/enrollments/validate", strings.Repeat(" ", 65<<10), http.StatusBadRequest},
		{"trailing", token, "/v1/enrollments/validate", string(body) + "{}", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", tt.path, strings.NewReader(tt.body))
			r.Header.Set("Authorization", "Bearer "+tt.auth)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tt.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("cacheable credential response")
			}
		})
	}

	// A request the operator can correct gets its reason.
	unsupported := valid
	unsupported.FeedGrants = []string{"nmea"}
	w := operatorRequest(t, handler, token, "/v1/enrollments/validate", unsupported)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "unsupported feed grant") {
		t.Fatalf("correctable validate failure: %d %s", w.Code, w.Body.String())
	}

	// Trust material the control plane itself cannot read is reported in
	// summary, with the detail in its log and never the path in the response.
	var logged bytes.Buffer
	b.service.Log = slog.New(slog.NewTextHandler(&logged, nil))
	registry := filepath.Join(t.TempDir(), "absent-registry-dir", "registry.json")
	b.service.Manufacturers[0].RegistryKeys = []string{b.ab.RegistryPath}
	b.service.Manufacturers[0].Registry = registry
	hardware := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	w = operatorRequest(t, handler, token, "/v1/enrollments/validate", hardware)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "registry could not be read") {
		t.Fatalf("unreadable registry: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "absent-registry-dir") {
		t.Fatalf("server path reached the response: %s", w.Body.String())
	}
	if !strings.Contains(logged.String(), "absent-registry-dir") {
		t.Fatalf("detail not logged server-side:\n%s", logged.String())
	}

	// A transaction the control plane could not complete, or a request that
	// ended first, is answered as retryable rather than as a rejection.
	for name, err := range map[string]error{
		"serialization failure": &pgconn.PgError{Code: "40001", Message: "could not serialize access"},
		"deadlock":              &pgconn.PgError{Code: "40P01", Message: "deadlock detected"},
		"cancelled request":     fmt.Errorf("begin: %w", context.Canceled),
	} {
		w := httptest.NewRecorder()
		if reportRejection(w, err, "enrollment rejected") {
			t.Fatalf("%s reported as success", name)
		}
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "retry the same request") {
			t.Fatalf("%s: %d %q %s", name, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
		if strings.Contains(w.Body.String(), "serialize") || strings.Contains(w.Body.String(), "deadlock") {
			t.Fatalf("%s: database detail reached the response: %s", name, w.Body.String())
		}
	}
	w = httptest.NewRecorder()
	if reportRejection(w, &pgconn.PgError{Code: "23505", Message: "duplicate key"}, "enrollment rejected"); w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("other database failure: %d %s", w.Code, w.Body.String())
	}
}
