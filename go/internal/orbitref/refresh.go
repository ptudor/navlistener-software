package orbitref

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const (
	refreshInterval = 15 * time.Minute
	// The first merged file has routinely appeared after 01:00 UTC.
	// Try the stream product first during the first six refresh intervals.
	rolloverWindow   = 90 * time.Minute
	publicationRetry = 5 * time.Minute
)

var errNotPublished = errors.New("orbit reference HTTP 404")

// Only the download goroutine owns this state. The catalogue and its disk
// cache hold the last successful product independently of the retry schedule.
type refreshState struct {
	day          string
	seeded       bool
	supplemented bool
	waiting      bool
	lastProduct  string
}

// Run performs bounded downloads independently of browser requests.
func (c *Catalogue) Run(ctx context.Context, log *slog.Logger) {
	if err := c.load(); err != nil {
		log.Warn("map orbit cache unavailable", "error", err)
	}
	var state refreshState
	for ctx.Err() == nil {
		delay := c.refresh(ctx, log, &state, time.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *Catalogue) refresh(ctx context.Context, log *slog.Logger, state *refreshState, now time.Time) time.Duration {
	now = now.UTC()
	day := now.Format(time.DateOnly)
	early := now.Sub(now.Truncate(24*time.Hour)) < rolloverWindow
	if day != state.day {
		*state = refreshState{day: day}
	}
	previous := now.AddDate(0, 0, -1)
	// Retain the wider merged roster. The stream often has later orbits
	// over midnight, including short-lived GLONASS positions. Neither
	// previous-day request can advance the current product's timestamp.
	if !state.seeded {
		if err := c.fetch(ctx, previous, now); err != nil {
			if ctx.Err() != nil {
				return refreshInterval
			}
			log.Warn("map previous-day orbit reference unavailable", "day", previous.Format(time.DateOnly), "error", err)
		} else {
			state.seeded = true
		}
	}
	if early && !state.supplemented {
		err := c.fetchProduct(ctx, streamProduct, previous, now)
		if err == nil {
			state.supplemented = true
		} else if ctx.Err() == nil && !errors.Is(err, errNotPublished) {
			log.Warn("map previous-day orbit supplement unavailable", "day", previous.Format(time.DateOnly), "error", err)
		}
	}

	primary, alternate := mergedProduct, streamProduct
	if early {
		primary, alternate = alternate, primary
	}
	err := c.fetchProduct(ctx, primary, now, now)
	missing := errors.Is(err, errNotPublished)
	if err != nil && ctx.Err() == nil && (missing || primary == streamProduct) {
		// Both files share the same host. Do not double the traffic for
		// ordinary merged-product transport errors or a server overload.
		if !missing {
			log.Warn("map stream orbit reference rejected", "day", day, "error", err)
		}
		primary = alternate
		err = c.fetchProduct(ctx, primary, now, now)
	}
	if ctx.Err() != nil {
		return refreshInterval
	}
	if err == nil {
		if state.waiting || state.lastProduct != primary {
			log.Info("map orbit reference updated", "day", day, "product", primary)
			state.waiting = false
			state.lastProduct = primary
		}
		return refreshInterval
	}
	if early && missing && errors.Is(err, errNotPublished) && (state.seeded || state.supplemented) {
		if !state.waiting {
			log.Info("waiting for today's map orbit reference", "day", day, "retry", publicationRetry)
			state.waiting = true
		}
		return publicationRetry
	}
	log.Warn("map orbit reference unavailable", "day", day, "product", primary, "error", err)
	return refreshInterval
}
