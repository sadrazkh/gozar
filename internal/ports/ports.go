// Package ports lists the interfaces the panel API and main use to talk to the
// other subsystems, so each of them can be built and tested on its own.
package ports

import (
	"context"

	"gozar/internal/model"
)

// Certs is implemented by certs.Manager.
type Certs interface {
	// Status returns the certificate state of every host the domain serves.
	Status(d *model.Domain, hosts []string) []model.CertStatus
	// Sync reconciles managed certificates with the current configuration.
	// It returns quickly; issuing happens in the background.
	Sync(ctx context.Context) error
	// Retry forgets earlier failures of a domain and tries to issue again.
	Retry(ctx context.Context, domainID int64) error
}

// Checker is implemented by checker.Checker.
type Checker interface {
	// DNSStatus returns the last result without touching the network.
	DNSStatus(domainID int64) model.DNSStatus
	// CheckNow checks the domain's DNS and origins immediately.
	CheckNow(ctx context.Context, domainID int64) (model.DNSStatus, error)
}

// Geo is implemented by geo.DB.
type Geo interface {
	Info() model.GeoInfo
	// Update downloads the database now and swaps it in.
	Update(ctx context.Context) error
}

// Cache is implemented by cache.Cache.
type Cache interface {
	// Purge drops a domain's cached objects. path "" means all of them;
	// otherwise only objects whose URL path has that prefix.
	Purge(domainID int64, path string) int
	Stats() model.CacheStats
}

// Notifier is implemented by notify.Notifier.
type Notifier interface {
	// Send delivers an alert on every configured channel and returns the
	// joined errors of the channels that failed.
	Send(ctx context.Context, a model.Alert) error
}
