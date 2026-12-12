// Package publicip learns the public IPv4 address this process reaches the
// internet from, by asking DNS servers that answer with the address a query
// came from (Google's o-o.myaddr.l.google.com, OpenDNS's myip.opendns.com,
// Cloudflare's whoami.cloudflare), and by taking the answer a quorum agrees on.
package publicip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// Query is one way to ask for the public address.
type Query struct {
	// Name identifies the query in status and metrics.
	Name string
	// Server is host or host:port; port 53 when left out.
	Server string
	// Query is the name to look up.
	Query string
	// Type is A or TXT.
	Type string
	// Class is IN or CH; IN when empty.
	Class string
}

// Defaults are the queries used when a record names none: three providers,
// each asked at a server that answers for the name itself, so no recursive
// resolver stands between the operator and the answer.
func Defaults() []Query {
	return []Query{
		{Name: "google", Server: "ns1.google.com", Query: "o-o.myaddr.l.google.com", Type: "TXT", Class: "IN"},
		{Name: "opendns", Server: "resolver1.opendns.com", Query: "myip.opendns.com", Type: "A", Class: "IN"},
		{Name: "cloudflare", Server: "1.1.1.1", Query: "whoami.cloudflare", Type: "TXT", Class: "CH"},
	}
}

// Lookuper answers one Query.
type Lookuper interface {
	Lookup(ctx context.Context, q Query) (netip.Addr, error)
}

// DNSLookuper asks over UDP on IPv4 (falling back to TCP when the answer is
// truncated), so the address the server sees, and answers with, is IPv4.
type DNSLookuper struct {
	// Timeout for one exchange; 5s when zero.
	Timeout time.Duration
	// Attempts per query; 2 when zero.
	Attempts int
}

// Lookup asks q's server and returns the IPv4 address in its answer.
func (l DNSLookuper) Lookup(ctx context.Context, q Query) (netip.Addr, error) {
	timeout := l.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	attempts := l.Attempts
	if attempts == 0 {
		attempts = 2
	}

	qtype, ok := dns.StringToType[strings.ToUpper(q.Type)]
	if !ok || (qtype != dns.TypeA && qtype != dns.TypeTXT) {
		return netip.Addr{}, fmt.Errorf("unsupported type %q", q.Type)
	}
	class := strings.ToUpper(q.Class)
	if class == "" {
		class = "IN"
	}
	qclass, ok := dns.StringToClass[class]
	if !ok || (qclass != dns.ClassINET && qclass != dns.ClassCHAOS) {
		return netip.Addr{}, fmt.Errorf("unsupported class %q", q.Class)
	}

	server := q.Server
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "53")
	}

	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(q.Query), qtype)
	m.Question[0].Qclass = qclass
	m.RecursionDesired = false

	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return netip.Addr{}, err
		}
		r, err := exchange(ctx, m, server, "udp4", timeout)
		if err == nil && r.Truncated {
			r, err = exchange(ctx, m, server, "tcp4", timeout)
		}
		if err != nil {
			lastErr = err
			continue
		}
		if r.Rcode != dns.RcodeSuccess {
			return netip.Addr{}, fmt.Errorf("%s answered %s", q.Server, dns.RcodeToString[r.Rcode])
		}
		return parse(r.Answer, qtype)
	}
	return netip.Addr{}, lastErr
}

func exchange(ctx context.Context, m *dns.Msg, server, network string, timeout time.Duration) (*dns.Msg, error) {
	c := &dns.Client{Net: network, Timeout: timeout}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, _, err := c.ExchangeContext(ctx, m, server)
	return r, err
}

// parse finds the first IPv4 address in an answer.
func parse(answer []dns.RR, qtype uint16) (netip.Addr, error) {
	for _, rr := range answer {
		switch v := rr.(type) {
		case *dns.A:
			if qtype != dns.TypeA {
				continue
			}
			if a, ok := netip.AddrFromSlice(v.A); ok && a.Unmap().Is4() {
				return a.Unmap(), nil
			}
		case *dns.TXT:
			if qtype != dns.TypeTXT {
				continue
			}
			for _, s := range v.Txt {
				if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil && a.Unmap().Is4() {
					return a.Unmap(), nil
				}
			}
		}
	}
	return netip.Addr{}, errors.New("no IPv4 address in the answer")
}

// Answer is what one Query returned.
type Answer struct {
	Name string
	Addr netip.Addr
	Err  error
}

// Ask runs every query at once and returns their answers in query order.
func Ask(ctx context.Context, l Lookuper, queries []Query) []Answer {
	answers := make([]Answer, len(queries))
	done := make(chan struct{}, len(queries))
	for i, q := range queries {
		go func() {
			defer func() { done <- struct{}{} }()
			a, err := l.Lookup(ctx, q)
			answers[i] = Answer{Name: q.Name, Addr: a, Err: err}
		}()
	}
	for range queries {
		<-done
	}
	return answers
}

// Majority is the default quorum for n queries.
func Majority(n int) int {
	return n/2 + 1
}

// Decide returns the address at least quorum answers agree on. When none
// reaches quorum, ok is false and votes is the best count any address got.
func Decide(answers []Answer, quorum int) (addr netip.Addr, votes int, ok bool) {
	counts := map[netip.Addr]int{}
	for _, a := range answers {
		if a.Err == nil && a.Addr.IsValid() {
			counts[a.Addr]++
		}
	}
	// Deterministic: highest count, then lowest address.
	addrs := make([]netip.Addr, 0, len(counts))
	for a := range counts {
		addrs = append(addrs, a)
	}
	sort.Slice(addrs, func(i, j int) bool {
		if counts[addrs[i]] != counts[addrs[j]] {
			return counts[addrs[i]] > counts[addrs[j]]
		}
		return addrs[i].Less(addrs[j])
	})
	if len(addrs) == 0 {
		return netip.Addr{}, 0, false
	}
	best := addrs[0]
	if quorum < 1 {
		quorum = 1
	}
	return best, counts[best], counts[best] >= quorum
}

// IsPublic reports whether a is a global unicast address that isn't in a
// private, shared (CGNAT), documentation or benchmarking range.
func IsPublic(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
}
