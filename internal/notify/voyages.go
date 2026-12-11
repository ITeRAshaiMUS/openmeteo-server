package notify

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/alertsrc"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify/store"
	"openmeteo-server/internal/readstore"
)

// voyageWindow: older events are not announced (a backfill writes months of them). It must stay
// well under the 30 days notify_seen remembers, or events would be announced again.
const voyageWindow = 24 * time.Hour

// CheckVoyages announces the recent departures and arrivals that were not announced yet and returns
// how many. Calls may overlap: each event is claimed and announced in one transaction.
func CheckVoyages(ctx context.Context, db *pgxpool.Pool) (int, error) {
	events, err := alertsrc.For(db).VoyageEvents(ctx, time.Now().Add(-voyageWindow))
	if err != nil {
		return 0, err
	}
	made := 0
	for _, e := range events {
		n, ok := voyageNotification(e, config.Get().Ramus.Timezone)
		if !ok {
			continue
		}
		claimed := false
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) (err error) {
			claimed, err = store.ClaimOne(ctx, tx, fmt.Sprintf("voyage:%d:%s", e.VoyageID, e.Kind))
			if err != nil || !claimed {
				return err
			}
			return store.InsertNotification(ctx, tx, n)
		})
		if err != nil {
			return made, err
		}
		if claimed {
			made++
		}
	}
	return made, nil
}

// voyageNotification describes an event (times in the RAMUS timezone, UTC+tz); ok is false for
// kinds that are not announced.
func voyageNotification(e readstore.VoyageEvent, tz int) (n store.NewNotification, ok bool) {
	place := func(name *string) string {
		if name == nil || *name == "" {
			return "an unknown place"
		}
		return *name
	}
	at := e.Ts.UTC().Add(time.Duration(tz)*time.Hour).Format("2006-01-02 15:04") + fmt.Sprintf(" (UTC%+d)", tz)
	n.Lat, n.Lon = e.Lat, e.Lon
	switch e.Kind {
	case "departed":
		n.Kind = "voyage-departed"
		n.Title = e.AssetName + " departed from " + place(e.FromName)
		n.Body = strp("Departed at " + at)
		n.Color = strp("#0ea5e9")
	case "arrived":
		n.Kind = "voyage-arrived"
		n.Title = e.AssetName + " arrived at " + place(e.ToName)
		parts := []string{"Arrived at " + at, "from " + place(e.FromName)}
		if e.DurationMin != nil {
			parts = append(parts, voyageDuration(*e.DurationMin))
		}
		if e.DistanceNm != nil {
			parts = append(parts, jsNum(round1(*e.DistanceNm))+" nm")
		}
		n.Body = strp(strings.Join(parts, " · "))
		n.Color = strp("#22c55e")
	default: // a gap is only recorded: announcing it would be noise
		return n, false
	}
	return n, true
}

// voyageDuration is e.g. "45 min", "12 h 30 min" or "2 d 4 h".
func voyageDuration(minutes float64) string {
	m := int(math.Round(minutes))
	switch {
	case m < 60:
		return fmt.Sprintf("%d min", m)
	case m < 24*60:
		return fmt.Sprintf("%d h %d min", m/60, m%60)
	}
	return fmt.Sprintf("%d d %d h", m/(24*60), m/60%24)
}
