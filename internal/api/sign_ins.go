package api

import (
	"math"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// wrongSignIns is how often somebody can be wrong in a row.
	wrongSignIns = 20
	// signInReturns is when one of these attempts comes back.
	signInReturns = 10 * time.Second
	// signInAddresses limits the memory for somebody who has many addresses.
	signInAddresses = 10_000
)

// signIns slows down an address from which many wrong passwords come. Each of them
// is as much work for the server as a right one, and there are more names to try
// than accounts, which have a limit of their own.
type signIns struct {
	now   func() time.Time
	mutex sync.Mutex
	// full says for an address when it has all its attempts back.
	full map[netip.Prefix]time.Time
}

func newSignIns(now func() time.Time) *signIns {
	return &signIns{now: now, full: map[netip.Prefix]time.Time{}}
}

// try takes an attempt, or says how long to wait for the next one.
func (signIns *signIns) try(from netip.Prefix) time.Duration {
	signIns.mutex.Lock()
	defer signIns.mutex.Unlock()
	now := signIns.now()
	full := signIns.full[from]
	if full.Before(now) {
		full = now
	}
	full = full.Add(signInReturns)
	if wait := full.Sub(now) - wrongSignIns*signInReturns; wait > 0 {
		return wait
	}
	if len(signIns.full) >= signInAddresses {
		signIns.forget(now)
	}
	signIns.full[from] = full
	return 0
}

// giveBack is for an attempt with the right password.
func (signIns *signIns) giveBack(from netip.Prefix) {
	signIns.mutex.Lock()
	defer signIns.mutex.Unlock()
	if full, known := signIns.full[from]; known {
		signIns.full[from] = full.Add(-signInReturns)
	}
}

// forget makes room: first those who have waited long enough, and then anybody.
func (signIns *signIns) forget(now time.Time) {
	for from, full := range signIns.full {
		if !full.After(now) {
			delete(signIns.full, from)
		}
	}
	for from := range signIns.full {
		if len(signIns.full) < signInAddresses {
			return
		}
		delete(signIns.full, from)
	}
}

// signInFrom is where a request comes from. A proxy in front of the gallery is on
// the same machine or in the same network, and puts the address of the visitor at
// the end of X-Forwarded-For. What a visitor from elsewhere has put there before is
// not read. Somebody in the network itself can say anything, and then meets only the
// limit of the account. With IPv6, one connection has a whole network of addresses.
func signInFrom(request *http.Request) netip.Prefix {
	peer, err := netip.ParseAddrPort(request.RemoteAddr)
	if err != nil {
		return netip.Prefix{}
	}
	from := peer.Addr().Unmap()
	entries := strings.Split(strings.Join(request.Header.Values("X-Forwarded-For"), ","), ",")
	for index := len(entries) - 1; index >= 0 && (from.IsPrivate() || from.IsLoopback() || from.IsLinkLocalUnicast()); index-- {
		before, err := netip.ParseAddr(strings.TrimSpace(entries[index]))
		if err != nil {
			break
		}
		from = before.Unmap()
	}
	bits := 32
	if from.Is6() {
		bits = 64
	}
	network, _ := from.WithZone("").Prefix(bits)
	return network
}

// seconds is for Retry-After, which knows no parts of a second.
func seconds(wait time.Duration) int { return int(math.Ceil(wait.Seconds())) }
