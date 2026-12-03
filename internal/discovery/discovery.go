// Package discovery is the only droidlink package that imports zeroconf. It
// knows nothing about adb or interactive UI.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/libp2p/zeroconf/v2"

	"droidlink/internal/types"
)

// ErrUnavailable indicates mDNS discovery could not be started, typically
// because a multicast UDP socket could not be opened (missing network
// interface, firewall, or sandboxing).
var ErrUnavailable = errors.New("discovery: mDNS unavailable")

const (
	servicePairing = "_adb-tls-pairing._tcp"
	serviceConnect = "_adb-tls-connect._tcp"
	domain         = "local."

	entriesBuffer = 8

	// settleWindow is how long browse keeps collecting after the first
	// device answers, so other devices nearby still reach the picker.
	settleWindow = 500 * time.Millisecond

	// requeryInterval bounds each zeroconf session. A new session sends a
	// fresh query at once, sidestepping zeroconf's backoff (first re-query
	// after 4s, then 1.5-2.5x longer, up to 60s), so a missed announcement
	// is retried within this interval.
	requeryInterval = 2 * time.Second
)

// zeroconfBrowse is the mDNS browse entry point, replaced in tests.
var zeroconfBrowse = zeroconf.Browse //nolint:gochecknoglobals // test seam for the mDNS boundary

// Options configures a browse operation.
type Options struct {
	Timeout time.Duration
	// ReturnEarly stops settleWindow after the first device answers instead
	// of waiting out Timeout. Suits a picker, not a full inventory.
	ReturnEarly bool
}

// BrowsePairing browses _adb-tls-pairing._tcp, the service Android
// advertises only while the device's "pair with code" screen is open.
func BrowsePairing(ctx context.Context, opts Options) ([]types.Device, error) {
	return browse(ctx, servicePairing, types.ServicePairing, opts)
}

// BrowseConnect browses _adb-tls-connect._tcp, the service Android
// advertises whenever Wireless Debugging is toggled on, regardless of
// pairing state.
func BrowseConnect(ctx context.Context, opts Options) ([]types.Device, error) {
	return browse(ctx, serviceConnect, types.ServiceConnect, opts)
}

// browse runs browseRequery until browseCtx is done (or a hard failure,
// e.g. no usable multicast interface); browseRequery closes entries right
// before returning. A collector goroutine drains entries into devices and
// exits once that close happens. With opts.ReturnEarly, the first device
// starts settleWindow, after which browse returns.
func browse(ctx context.Context, service string, svcType types.ServiceType, opts Options) ([]types.Device, error) {
	browseCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	entries := make(chan *zeroconf.ServiceEntry, entriesBuffer)

	var (
		mu      sync.Mutex
		devices []types.Device
		seen    = make(map[string]bool)
	)

	done := make(chan struct{})

	go func() {
		defer close(done)

		var settle sync.Once

		for entry := range entries {
			device := fromServiceEntry(entry, svcType)
			if device.Host == "" {
				continue
			}

			mu.Lock()

			if !seen[device.Endpoint()] {
				seen[device.Endpoint()] = true

				devices = append(devices, device)
			}

			mu.Unlock()

			if opts.ReturnEarly {
				settle.Do(func() { time.AfterFunc(settleWindow, cancel) })
			}
		}
	}()

	err := browseRequery(browseCtx, service, entries)

	<-done

	// Distinguish a real SIGINT/parent cancellation from opts.Timeout simply
	// elapsing (which only cancels browseCtx, not ctx) so callers can react
	// to the former without treating "found nothing before timeout" as an
	// error.
	if parentErr := ctx.Err(); parentErr != nil {
		return nil, parentErr
	}

	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	mu.Lock()
	defer mu.Unlock()

	return devices, nil
}

// browseRequery runs zeroconf browse sessions back to back, each at most
// requeryInterval long, forwarding their entries to out until ctx is done.
// It closes out before returning, like zeroconf.Browse.
// ponytail: each session opens fresh multicast sockets; switch to
// zeroconf's own client if this churn ever matters.
func browseRequery(ctx context.Context, service string, out chan<- *zeroconf.ServiceEntry) error {
	defer close(out)

	for ctx.Err() == nil {
		sessionCtx, cancel := context.WithTimeout(ctx, requeryInterval)
		in := make(chan *zeroconf.ServiceEntry, entriesBuffer)
		forwarded := make(chan struct{})

		// Drain in until the session closes it, so Browse never blocks.
		go func() {
			defer close(forwarded)

			for entry := range in {
				select {
				case out <- entry:
				case <-ctx.Done():
				}
			}
		}()

		err := zeroconfBrowse(sessionCtx, service, domain, in)

		cancel()
		<-forwarded

		if err != nil {
			return err
		}
	}

	return nil
}
