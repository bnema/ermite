// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"crypto/ed25519"
	"sync"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

const mirrorQueueSize = 64

// MirrorsConfig supplies the mirror use case's dependencies.
type MirrorsConfig struct {
	Store        ports.MirrorStore
	Keys         ports.MirrorKeyStore
	Sealer       ports.SecretSealer
	Pusher       ports.MirrorPusher
	Meta         ports.RepoMetaStore
	Git          ports.GitRepos
	Reader       ports.RepoReader
	Bus          ports.EventBus
	Clock        ports.Clock
	PublicURL    string
	ScheduleTick time.Duration
	Workers      int
	QueueSize    int // jobs waiting for a worker; default 64
	// SyncWait bounds how long a manual sync (Sync, SyncAll) holds its caller; past it the
	// result is Queued and the push continues. Default DefaultMirrorSyncWait.
	SyncWait time.Duration
	// ValidateURL checks a resolved mirror URL; default domain.ValidateMirrorURL. Tests of
	// local transports inject a permissive check.
	ValidateURL func(string) error
}

// mirrorGen counts the changes of a repository (dirty) and the count the last successful
// sync saw (clean, meaningful once cleanKnown).
type mirrorGen struct {
	dirty, clean uint64
	cleanKnown   bool
}

// Mirrors manages outbound repository mirrors.
type Mirrors struct {
	cfg      MirrorsConfig
	configMu sync.RWMutex // configuration changes; held for reads only around store reads and writes, never during a push
	mu       sync.Mutex
	gens     map[domain.RepoID]mirrorGen     // by repository ID: a repository created again under a name starts clean
	flights  map[domain.RepoID]*mirrorFlight // by repository ID
	flightWG sync.WaitGroup                  // one per flight, for tests that wait for the queue to drain
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	start    sync.Once
	closed   bool
	jobs     chan domain.RepoID

	scheduleMu sync.Mutex
	lastMinute time.Time
	deferred   map[domain.RepoID]struct{} // due, but the queue was full

	keyMu      sync.Mutex
	key        ed25519.PrivateKey
	keyCreated time.Time
}

// NewMirrors builds the mirror use case.
func NewMirrors(cfg MirrorsConfig) *Mirrors {
	if cfg.ScheduleTick <= 0 {
		cfg.ScheduleTick = time.Second
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 2
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = mirrorQueueSize
	}
	if cfg.SyncWait <= 0 {
		cfg.SyncWait = DefaultMirrorSyncWait
	}
	if cfg.ValidateURL == nil {
		cfg.ValidateURL = domain.ValidateMirrorURL
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Mirrors{
		cfg: cfg, ctx: ctx, cancel: cancel,
		gens:       make(map[domain.RepoID]mirrorGen),
		flights:    make(map[domain.RepoID]*mirrorFlight),
		deferred:   make(map[domain.RepoID]struct{}),
		jobs:       make(chan domain.RepoID, cfg.QueueSize),
		lastMinute: cfg.Clock.Now().UTC().Truncate(time.Minute),
	}
}
