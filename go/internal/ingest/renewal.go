package ingest

import (
	"context"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/renewal"
	"github.com/ptudor/navlistener/internal/wire"
)

func deviceRenewalRequest(c identity.ObserverContext, action string) renewal.Request {
	return renewal.Request{Action: action, Observer: c.ObserverID, Enrollment: c.EnrollmentID, Issuer: c.IssuerSPKI, Fingerprint: c.CredentialFingerprint}
}

// Limit database work per authenticated session independently for polls and
// submissions, so a CSR can immediately follow the poll that requested it.
type renewalCadence struct{ poll, csr time.Time }

func (r *renewalCadence) request(c identity.ObserverContext, payload []byte, now time.Time) (renewal.Request, bool) {
	q := deviceRenewalRequest(c, "poll")
	if len(payload) == 1 && payload[0] == 'P' && now.Sub(r.poll) >= 10*time.Second {
		r.poll = now
		return q, true
	}
	if len(payload) > 1+renewal.IDSize && len(payload) <= 1+renewal.IDSize+renewal.MaxCSR && payload[0] == 'S' && now.Sub(r.csr) >= 10*time.Second {
		q.Action, q.ID, q.CSR = "csr", string(payload[1:1+renewal.IDSize]), string(payload[1+renewal.IDSize:])
		if renewal.ValidID(q.ID) {
			r.csr = now
			return q, true
		}
	}
	return renewal.Request{}, false
}

func (p *PushServer) replyRenewal(ctx context.Context, w *connWriter, q renewal.Request) error {
	reply, err := p.renewal(ctx, q)
	if err != nil {
		// A relay outage leaves the working observation stream available.
		p.log.Warn("device renewal temporarily unavailable", "observer", q.Observer, "error", err)
		return nil
	}
	if !renewal.ValidID(reply.ID) {
		return nil
	}
	switch reply.Action {
	case "csr":
		return w.write(wire.RenewalReply, append([]byte{'R'}, reply.ID...))
	case "offer":
		if len(reply.Leaves) > 0 && len(reply.Leaves)+1+renewal.IDSize <= renewal.MaxOffer {
			return w.write(wire.RenewalReply, append(append([]byte{'D'}, reply.ID...), reply.Leaves...))
		}
	}
	return nil
}
