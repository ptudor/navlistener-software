package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/authority"
	"github.com/ptudor/navlistener/internal/authorization"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/renewal"
	"github.com/ptudor/navlistener/internal/testauthority"
	"github.com/ptudor/navlistener/internal/wire"
)

func TestRenewalWindow(t *testing.T) {
	end := time.Date(2034, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, v := range []struct{ life, window time.Duration }{{5 * 365 * 24 * time.Hour, 365 * 24 * time.Hour}, {30 * 24 * time.Hour, 10 * 24 * time.Hour}} {
		leaf := &x509.Certificate{NotBefore: end.Add(-v.life), NotAfter: end}
		if renewalDue(end.Add(-v.window-time.Second), leaf) || !renewalDue(end.Add(-v.window), leaf) {
			t.Fatal(v)
		}
	}
}

// Real PostgreSQL grants, operator HTTP, local device relay and GNF1 mutual TLS.
// The two independent private issuing keys here are ephemeral test fixtures.
func TestRemoteRenewalEndToEnd(t *testing.T) {
	db := testDatabase(t)
	b := newBench(t)
	second, otherSigner := b.ab.AddIssuer(t, "second independent issuer")
	b.config.OperationalAuthorities[0] = b.ab.Config
	set, err := authority.New(b.config.OperationalAuthorities, map[string]bool{"ab": true, "cd": true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b.service.Authorities, b.config.Set, b.service.DB = set, set, db
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(b.service.Initialize(ctx, b.config))
	r := b.request(t, b.ab.ManufacturerKeys[0], b.ab.ManufacturerKeys[1])
	old, key, csr := b.ab.Leaf(t, r.ObserverID)
	oldAlt := testauthority.Cert(t, old, second, &key.PublicKey, otherSigner)
	pemCert := func(c *x509.Certificate) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	r.CSRPEM, r.CertificatePEM, r.AlternateCertificatePEM = csr, pemCert(old), pemCert(oldAlt)
	id, token, err := b.service.Enroll(ctx, "bench", r)
	check(err)
	check(b.service.Initialize(ctx, b.config)) // migration on an already enrolled station
	t.Setenv("PGOPTIONS", "-c search_path="+db.Config().ConnConfig.RuntimeParams["search_path"])
	provider, err := authorization.NewDatabase(ctx, os.Getenv("NAVLISTENER_CONTROL_TEST_DSN"), time.Second, slog.Default())
	check(err)
	defer provider.Close()
	directory, err := os.MkdirTemp("", "renew-sock-")
	check(err)
	defer os.RemoveAll(directory)
	sock := filepath.Join(directory, "device")
	ln, err := net.Listen("unix", sock)
	check(err)
	relay := &http.Server{Handler: renewal.Handler(b.service.DeviceRenewal)}
	defer relay.Close()
	go relay.Serve(ln)

	dir := t.TempDir()
	serverKey := testauthority.Key(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(900), DNSNames: []string{"collector.test"}, Subject: pkix.Name{CommonName: "collector.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	serverCert := testauthority.Cert(t, tmpl, b.ab.Roots[0], &serverKey.PublicKey, b.ab.RootKeys[0])
	der, err := x509.MarshalECPrivateKey(serverKey)
	check(err)
	pc := config.Push{Addr: "127.0.0.1:0", TLSCert: testauthority.Write(t, dir, "server.pem", "CERTIFICATE", serverCert.Raw),
		TLSKey: testauthority.Write(t, dir, "tls.key", "EC PRIVATE KEY", der), RequireClientCertificate: true, Authorities: set, AckInterval: 100 * time.Millisecond, MaxConns: 16}
	frames := make(chan *ingest.RawFrame, 16)
	srv, err := ingest.NewPushServer(pc, frames, provider, slog.New(slog.NewTextHandler(io.Discard, nil)))
	check(err)
	srv.SetCollectorInstance(r.CollectorInstanceID)
	srv.SetRenewal(renewal.Client(sock))
	push, err := srv.Listen()
	check(err)
	defer push.Close()
	go srv.Serve(ctx, push)
	roots := x509.NewCertPool()
	roots.AddCert(b.ab.Roots[0])
	dial := func(c *x509.Certificate, accept bool) net.Conn {
		t.Helper()
		conn, err := tls.Dial("tcp", push.Addr().String(), &tls.Config{RootCAs: roots, ServerName: "collector.test", Certificates: []tls.Certificate{{Certificate: [][]byte{c.Raw}, PrivateKey: key}}})
		check(err)
		check(conn.SetDeadline(time.Now().Add(8 * time.Second)))
		check(wire.WriteMagic(conn))
		check(wire.WriteHello(conn, wire.HelloMsg{Station: r.ObserverID, Token: token, Feed: "ubx", Session: "gps-boot"}))
		typ, msg, err := wire.ReadFrame(conn)
		check(err)
		var ack wire.WelcomeMsg
		check(json.Unmarshal(msg, &ack))
		if typ != wire.Welcome || ack.OK != accept || (ack.OK && !ack.Renewal) {
			t.Fatalf("unexpected welcome: %+v", ack)
		}
		return conn
	}
	secret := strings.Repeat("s", 32)
	h := sha256.Sum256([]byte(secret))
	handler := b.service.Handler("op", hex.EncodeToString(h[:]))
	api := func(action string, q RenewalAction, ok bool) Renewal {
		t.Helper()
		data, err := json.Marshal(q)
		check(err)
		req := httptest.NewRequest("POST", "/v1/renewals/"+action, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+secret)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if (res.Code == 200) != ok {
			t.Fatalf("%s: %d %s", action, res.Code, res.Body.String())
		}
		var j Renewal
		if ok {
			check(json.Unmarshal(res.Body.Bytes(), &j))
		}
		return j
	}
	q := RenewalAction{Observer: r.ObserverID}
	// An early poll is inert. PONG fences the preceding poll/submission.
	fence := func(c net.Conn) {
		t.Helper()
		check(wire.WriteFrame(c, wire.Ping, nil))
		ft, _, e := wire.ReadFrame(c)
		check(e)
		if ft != wire.Pong {
			t.Fatalf("unexpected frame %v", ft)
		}
	}
	poll := func(c net.Conn) { t.Helper(); check(wire.WriteFrame(c, wire.RenewalRequest, []byte("P"))) }
	first := dial(old, true)
	poll(first)
	fence(first)
	first.Close()
	if jobs, e := b.service.RenewalQueue(ctx); e != nil || len(jobs) != 0 {
		t.Fatal(jobs, e)
	}
	job := api("start", q, true)
	q.ID = job.ID
	if job.State != "requested" || api("start", q, true).ID != q.ID {
		t.Fatal("duplicate force trigger")
	}
	api("approve", q, false)
	canceled := api("cancel", q, true)
	if canceled.State != "canceled" {
		t.Fatal(canceled)
	}
	first = dial(oldAlt, true)
	poll(first)
	fence(first)
	first.Close()
	if j := api("status", q, true); j.State != "canceled" {
		t.Fatal(j)
	}
	q.ID = ""
	job = api("start", q, true)
	q.ID = job.ID
	current := dial(oldAlt, true)
	poll(current)
	typ, challenge, err := wire.ReadFrame(current)
	check(err)
	if typ != wire.RenewalReply || string(challenge) != "R"+q.ID {
		t.Fatal("no matching request")
	}
	submit := func(c net.Conn, value string) {
		t.Helper()
		check(wire.WriteFrame(c, wire.RenewalRequest, []byte("S"+q.ID+value)))
		fence(c)
	}
	_, _, wrong := b.ab.Leaf(t, r.ObserverID)
	submit(current, wrong)
	current.Close()
	if j := api("status", q, true); j.State != "requested" {
		t.Fatal("substituted key accepted")
	}
	current = dial(old, true)
	// Generate a fresh request with the original slot key.
	der, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: r.ObserverID}, DNSNames: []string{r.ObserverID}}, key)
	check(err)
	fresh := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	submit(current, fresh)
	current.Close()
	if j := api("status", q, true); j.State != "pending" || j.CSR != fresh {
		t.Fatal(j)
	}
	newTmpl := *old
	newTmpl.SerialNumber = big.NewInt(301)
	newTmpl.NotAfter = time.Now().Add(3 * time.Hour)
	firstNew := testauthority.Cert(t, &newTmpl, b.ab.Issuers[0], &key.PublicKey, b.ab.IssuingKey)
	secondNew := testauthority.Cert(t, &newTmpl, second, &key.PublicKey, otherSigner)
	result := q
	result.Primary = pemCert(firstNew)
	result.Alternate = pemCert(secondNew)
	api("publish", result, false)
	api("approve", q, true)
	bad := result
	bad.Alternate = ""
	api("publish", bad, false)
	bad.Alternate = bad.Primary
	api("publish", bad, false)
	bad.Alternate = r.AlternateCertificatePEM
	api("publish", bad, false)
	if j := api("publish", result, true); j.State != "offered" {
		t.Fatal(j)
	}
	api("publish", result, true)
	api("cancel", q, false)
	provider.InvalidateAll()
	for _, before := range []*x509.Certificate{old, oldAlt} {
		conn := dial(before, true)
		poll(conn)
		ft, offer, err := wire.ReadFrame(conn)
		check(err)
		conn.Close()
		want := "D" + q.ID + base64.StdEncoding.EncodeToString(firstNew.Raw) + " " + base64.StdEncoding.EncodeToString(secondNew.Raw)
		if ft != wire.RenewalReply || string(offer) != want {
			t.Fatal("lost/replayed delivery mismatch")
		}
	}
	conn := dial(firstNew, true)
	conn.Close() // power loss before durable installation receipt
	if j := api("status", q, true); j.State != "offered" {
		t.Fatal(j)
	}
	conn = dial(secondNew, true)
	poll(conn)
	fence(conn)
	conn.Close()
	if j := api("status", q, true); j.State != "installed" || j.Enrollment != id || j.Confirmed != authority.Fingerprint(secondNew.Raw) {
		t.Fatal(j)
	}
	provider.InvalidateAll()
	for _, cert := range []*x509.Certificate{old, oldAlt} {
		dial(cert, false).Close()
	}
	for i, cert := range []*x509.Certificate{firstNew, secondNew} {
		link := dial(cert, true)
		seq := uint64(i + 1)
		record := wire.RawRecord{RecvUnixNs: time.Now().UnixNano(), SvID: 5, Raw: make([]byte, 40)}
		check(wire.WriteFrame(link, wire.Data, wire.EncodeData(seq, record)))
		deadline := time.After(3 * time.Second)
	receipt:
		for {
			select {
			case frame := <-frames:
				if frame.ScopeRevocation != nil {
					continue
				}
				if frame.Seq != seq || frame.Observer.EnrollmentID != id || frame.Observer.CredentialFingerprint != authority.Fingerprint(cert.Raw) {
					t.Fatal("renewed observation has the wrong enrollment or leaf")
				}
				break receipt
			case <-deadline:
				t.Fatal("renewed GPS observation did not arrive")
			}
		}
		link.Close()
	}
	// No wall-clock change on the test host: exercise the actual automatic policy.
	b.service.Now = func() time.Time { return firstNew.NotAfter.Add(-time.Minute) }
	due, err := b.service.ExpiringObservers(ctx)
	check(err)
	if len(due) != 1 || due[0].Observer != r.ObserverID || due[0].BothExpired {
		t.Fatal("offline due station missing", due)
	}
	conn = dial(firstNew, true)
	poll(conn)
	_, next, err := wire.ReadFrame(conn)
	check(err)
	conn.Close()
	if len(next) != 1+renewal.IDSize || next[0] != 'R' || string(next[1:]) == q.ID {
		t.Fatal("automatic renewal did not start")
	}
	check(b.service.Revoke(ctx, "op", id))
	provider.InvalidateAll()
	dial(secondNew, false).Close()
}
