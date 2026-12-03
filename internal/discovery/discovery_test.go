//nolint:testpackage // exercises the unexported mDNS seam
package discovery

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

// fakeBrowse mimics zeroconf.Browse: it runs session (which may send
// entries), then blocks until ctx is done and closes entries on return.
// It counts sessions so tests can assert re-querying.
func fakeBrowse(
	t *testing.T,
	calls *atomic.Int32,
	session func(n int32, ctx context.Context, entries chan<- *zeroconf.ServiceEntry),
) {
	t.Helper()

	original := zeroconfBrowse
	t.Cleanup(func() { zeroconfBrowse = original })

	zeroconfBrowse = func(ctx context.Context, _, _ string, entries chan<- *zeroconf.ServiceEntry, _ ...zeroconf.ClientOption) error {
		defer close(entries)

		n := calls.Add(1)
		if session != nil {
			session(n, ctx, entries)
		}

		<-ctx.Done()

		return nil
	}
}

func entry(instance, ip string, port int) *zeroconf.ServiceEntry {
	return &zeroconf.ServiceEntry{
		ServiceRecord: zeroconf.ServiceRecord{Instance: instance},
		Port:          port,
		AddrIPv4:      []net.IP{net.ParseIP(ip)},
	}
}

func TestBrowseReturnsSoonAfterFirstDevice(t *testing.T) {
	var calls atomic.Int32

	fakeBrowse(t, &calls, func(_ int32, _ context.Context, entries chan<- *zeroconf.ServiceEntry) {
		entries <- entry("phone", "192.168.1.10", 37000)
	})

	start := time.Now()

	devices, err := BrowsePairing(context.Background(), Options{Timeout: 5 * time.Second, ReturnEarly: true})
	if err != nil {
		t.Fatalf("BrowsePairing() error = %v", err)
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("BrowsePairing() took %s, want it to return soon after the first device", elapsed)
	}

	if len(devices) != 1 || devices[0].Endpoint() != "192.168.1.10:37000" {
		t.Fatalf("devices = %v, want one device at 192.168.1.10:37000", devices)
	}
}

func TestBrowseCollectsDevicesAnsweringWithinSettleWindow(t *testing.T) {
	var calls atomic.Int32

	fakeBrowse(t, &calls, func(n int32, _ context.Context, entries chan<- *zeroconf.ServiceEntry) {
		if n != 1 {
			return
		}

		entries <- entry("phone-a", "192.168.1.10", 37000)
		time.Sleep(100 * time.Millisecond)
		entries <- entry("phone-b", "192.168.1.11", 37001)
	})

	devices, err := BrowseConnect(context.Background(), Options{Timeout: 5 * time.Second, ReturnEarly: true})
	if err != nil {
		t.Fatalf("BrowseConnect() error = %v", err)
	}

	if len(devices) != 2 {
		t.Fatalf("devices = %v, want both devices", devices)
	}
}

func TestBrowseWithoutReturnEarlyCollectsForFullTimeout(t *testing.T) {
	var calls atomic.Int32

	fakeBrowse(t, &calls, func(n int32, _ context.Context, entries chan<- *zeroconf.ServiceEntry) {
		if n != 1 {
			return
		}

		entries <- entry("phone-a", "192.168.1.10", 37000)
		time.Sleep(settleWindow + 300*time.Millisecond)
		entries <- entry("phone-slow", "192.168.1.11", 37001)
	})

	devices, err := BrowseConnect(context.Background(), Options{Timeout: 1500 * time.Millisecond})
	if err != nil {
		t.Fatalf("BrowseConnect() error = %v", err)
	}

	if len(devices) != 2 {
		t.Fatalf("devices = %v, want the slow device too", devices)
	}
}

func TestBrowseWithNoDevicesWaitsFullTimeoutWithoutError(t *testing.T) {
	var calls atomic.Int32

	fakeBrowse(t, &calls, nil)

	timeout := 300 * time.Millisecond
	start := time.Now()

	devices, err := BrowsePairing(context.Background(), Options{Timeout: timeout})
	if err != nil {
		t.Fatalf("BrowsePairing() error = %v", err)
	}

	if len(devices) != 0 {
		t.Fatalf("devices = %v, want none", devices)
	}

	if elapsed := time.Since(start); elapsed < timeout {
		t.Fatalf("BrowsePairing() returned after %s, want at least %s", elapsed, timeout)
	}
}

func TestBrowseReportsUnavailableWhenMDNSFails(t *testing.T) {
	original := zeroconfBrowse
	t.Cleanup(func() { zeroconfBrowse = original })

	zeroconfBrowse = func(_ context.Context, _, _ string, entries chan<- *zeroconf.ServiceEntry, _ ...zeroconf.ClientOption) error {
		close(entries)

		return errors.New("no multicast interface")
	}

	_, err := BrowsePairing(context.Background(), Options{Timeout: time.Second})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("BrowsePairing() error = %v, want ErrUnavailable", err)
	}
}

func TestWaitForPairingInstanceRequeriesAfterMissedAnnouncement(t *testing.T) {
	var calls atomic.Int32

	// The first session never hears the device (a lost announcement); a
	// fresh query in a later session does.
	fakeBrowse(t, &calls, func(n int32, _ context.Context, entries chan<- *zeroconf.ServiceEntry) {
		if n >= 2 {
			entries <- entry("droidlink-abc", "192.168.1.10", 37000)
		}
	})

	device, err := WaitForPairingInstance(context.Background(), "droidlink-abc", 4*time.Second)
	if err != nil {
		t.Fatalf("WaitForPairingInstance() error = %v", err)
	}

	if device.Endpoint() != "192.168.1.10:37000" {
		t.Fatalf("device = %v, want 192.168.1.10:37000", device)
	}

	if got := calls.Load(); got < 2 {
		t.Fatalf("browse sessions = %d, want at least 2", got)
	}
}

func TestWaitForPairingInstanceIgnoresOtherInstancesAndTimesOut(t *testing.T) {
	var calls atomic.Int32

	fakeBrowse(t, &calls, func(_ int32, _ context.Context, entries chan<- *zeroconf.ServiceEntry) {
		entries <- entry("someone-else", "192.168.1.20", 37000)
	})

	_, err := WaitForPairingInstance(context.Background(), "droidlink-abc", 300*time.Millisecond)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("WaitForPairingInstance() error = %v, want ErrNotFound", err)
	}
}
