package publicip

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// serve runs a DNS server on 127.0.0.1 that answers like the providers do,
// and returns its address.
func serve(t *testing.T) string {
	t.Helper()
	mux := dns.NewServeMux()
	mux.HandleFunc("o-o.myaddr.l.google.com.", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.TXT{
			Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
			Txt: []string{"203.0.114.7"},
		})
		_ = w.WriteMsg(m)
	})
	mux.HandleFunc("myip.opendns.com.", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 0},
			A:   net.ParseIP("203.0.114.7"),
		})
		_ = w.WriteMsg(m)
	})
	mux.HandleFunc("whoami.cloudflare.", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		if r.Question[0].Qclass != dns.ClassCHAOS {
			m.Rcode = dns.RcodeRefused
		} else {
			m.Answer = append(m.Answer, &dns.TXT{
				Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassCHAOS, Ttl: 0},
				Txt: []string{"203.0.114.7"},
			})
		}
		_ = w.WriteMsg(m)
	})
	mux.HandleFunc("garbage.test.", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = append(m.Answer, &dns.TXT{
			Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 0},
			Txt: []string{"edns0-client-subnet 1.2.3.0/24", "not an address"},
		})
		_ = w.WriteMsg(m)
	})
	mux.HandleFunc(".", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeNameError)
		_ = w.WriteMsg(m)
	})

	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{PacketConn: pc, Handler: mux, NotifyStartedFunc: func() { close(started) }}
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return pc.LocalAddr().String()
}

func TestLookup(t *testing.T) {
	addr := serve(t)
	l := DNSLookuper{Timeout: 2 * time.Second, Attempts: 1}
	want := netip.MustParseAddr("203.0.114.7")

	for _, q := range []Query{
		{Name: "google", Server: addr, Query: "o-o.myaddr.l.google.com", Type: "TXT"},
		{Name: "opendns", Server: addr, Query: "myip.opendns.com", Type: "A", Class: "IN"},
		{Name: "cloudflare", Server: addr, Query: "whoami.cloudflare", Type: "TXT", Class: "CH"},
	} {
		got, err := l.Lookup(context.Background(), q)
		if err != nil {
			t.Errorf("%s: %v", q.Name, err)
			continue
		}
		if got != want {
			t.Errorf("%s: got %s, want %s", q.Name, got, want)
		}
	}

	for _, q := range []Query{
		{Name: "wrong class", Server: addr, Query: "whoami.cloudflare", Type: "TXT", Class: "IN"},
		{Name: "nxdomain", Server: addr, Query: "nothing.test", Type: "A"},
		{Name: "no address", Server: addr, Query: "garbage.test", Type: "TXT"},
		{Name: "type mismatch", Server: addr, Query: "myip.opendns.com", Type: "TXT"},
		{Name: "bad type", Server: addr, Query: "x.test", Type: "MX"},
		{Name: "bad class", Server: addr, Query: "x.test", Type: "A", Class: "HS"},
	} {
		if got, err := l.Lookup(context.Background(), q); err == nil {
			t.Errorf("%s: got %s, want an error", q.Name, got)
		}
	}
}

func TestLookupTimeout(t *testing.T) {
	// A UDP socket nobody answers on.
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	l := DNSLookuper{Timeout: 200 * time.Millisecond, Attempts: 2}
	start := time.Now()
	if _, err := l.Lookup(context.Background(), Query{Server: pc.LocalAddr().String(), Query: "x.test", Type: "A"}); err == nil {
		t.Fatal("want a timeout")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s", d)
	}
}

type fake map[string]string

func (f fake) Lookup(_ context.Context, q Query) (netip.Addr, error) {
	s, ok := f[q.Name]
	if !ok {
		return netip.Addr{}, errors.New("no answer")
	}
	return netip.MustParseAddr(s), nil
}

func TestAskAndDecide(t *testing.T) {
	qs := Defaults()
	cases := []struct {
		name    string
		answers fake
		quorum  int
		want    string
		votes   int
		ok      bool
	}{
		{"all agree", fake{"google": "1.1.1.2", "opendns": "1.1.1.2", "cloudflare": "1.1.1.2"}, 2, "1.1.1.2", 3, true},
		{"two of three", fake{"google": "1.1.1.2", "opendns": "1.1.1.2", "cloudflare": "9.9.9.8"}, 2, "1.1.1.2", 2, true},
		{"one down", fake{"google": "1.1.1.2", "cloudflare": "1.1.1.2"}, 2, "1.1.1.2", 2, true},
		{"all differ", fake{"google": "1.1.1.2", "opendns": "1.1.1.3", "cloudflare": "1.1.1.4"}, 2, "1.1.1.2", 1, false},
		{"only one answers", fake{"google": "1.1.1.2"}, 2, "1.1.1.2", 1, false},
		{"quorum one", fake{"google": "1.1.1.2"}, 1, "1.1.1.2", 1, true},
		{"none", fake{}, 2, "", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answers := Ask(context.Background(), c.answers, qs)
			if len(answers) != len(qs) {
				t.Fatalf("got %d answers", len(answers))
			}
			for i := range qs {
				if answers[i].Name != qs[i].Name {
					t.Fatalf("answer %d is %s, want %s", i, answers[i].Name, qs[i].Name)
				}
			}
			addr, votes, ok := Decide(answers, c.quorum)
			if ok != c.ok || votes != c.votes || (c.want != "" && addr.String() != c.want) {
				t.Fatalf("got %s/%d/%v, want %s/%d/%v", addr, votes, ok, c.want, c.votes, c.ok)
			}
		})
	}
}

func TestMajority(t *testing.T) {
	for n, want := range map[int]int{1: 1, 2: 2, 3: 2, 4: 3, 5: 3} {
		if got := Majority(n); got != want {
			t.Errorf("Majority(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestIsPublic(t *testing.T) {
	for s, want := range map[string]bool{
		"166.113.38.187": true,
		"8.8.8.8":        true,
		"10.0.0.1":       false,
		"172.16.5.4":     false,
		"192.168.0.200":  false,
		"100.64.1.1":     false,
		"100.127.255.1":  false,
		"100.128.0.1":    true,
		"127.0.0.1":      false,
		"169.254.1.1":    false,
		"0.0.0.0":        false,
		"203.0.113.9":    false,
		"240.0.0.1":      false,
		"224.0.0.1":      false,
	} {
		if got := IsPublic(netip.MustParseAddr(s)); got != want {
			t.Errorf("IsPublic(%s) = %v, want %v", s, got, want)
		}
	}
}

// TestLive asks the real providers, with network access:
// DDNS_LIVE=1 go test ./internal/publicip -run TestLive -v
func TestLive(t *testing.T) {
	if testing.Short() || os.Getenv("DDNS_LIVE") != "1" {
		t.Skip("set DDNS_LIVE=1 to ask the real providers")
	}
	answers := Ask(context.Background(), DNSLookuper{}, Defaults())
	for _, a := range answers {
		t.Logf("%s: %s %v", a.Name, a.Addr, a.Err)
	}
	addr, votes, ok := Decide(answers, Majority(len(answers)))
	if !ok {
		t.Fatalf("no quorum (best %s with %d)", addr, votes)
	}
	t.Logf("public address %s (%d votes)", addr, votes)
}
