package agent

import (
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func dnsMsg(t *testing.T, id uint16, response bool, rcode dnsmessage.RCode, name string, qtype dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, Response: response, RCode: rcode})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: qtype, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestDNSTracker(t *testing.T) {
	tr := newDNSTracker()
	k := flowKey{CgroupID: 7, LocalPort: 40000, RemotePort: 53, Proto: 17}
	const ms = uint64(time.Millisecond)

	// Answered in 3ms.
	tr.handle(dnsEvent{key: k, tsNs: 100 * ms, egress: true, data: dnsMsg(t, 1, false, 0, "cart.shop.svc.cluster.local.", dnsmessage.TypeA)})
	tr.handle(dnsEvent{key: k, tsNs: 103 * ms, egress: false, data: dnsMsg(t, 1, true, dnsmessage.RCodeSuccess, "cart.shop.svc.cluster.local.", dnsmessage.TypeA)})
	// Expected search-path miss.
	tr.handle(dnsEvent{key: k, tsNs: 110 * ms, egress: true, data: dnsMsg(t, 2, false, 0, "api.example.com.shop.svc.cluster.local.", dnsmessage.TypeAAAA)})
	tr.handle(dnsEvent{key: k, tsNs: 111 * ms, egress: false, data: dnsMsg(t, 2, true, dnsmessage.RCodeNameError, "api.example.com.shop.svc.cluster.local.", dnsmessage.TypeAAAA)})
	// SERVFAIL after 200ms.
	tr.handle(dnsEvent{key: k, tsNs: 120 * ms, egress: true, data: dnsMsg(t, 3, false, 0, "flaky.example.org.", dnsmessage.TypeA)})
	tr.handle(dnsEvent{key: k, tsNs: 320 * ms, egress: false, data: dnsMsg(t, 3, true, dnsmessage.RCodeServerFailure, "flaky.example.org.", dnsmessage.TypeA)})
	// Never answered.
	tr.handle(dnsEvent{key: k, tsNs: 130 * ms, egress: true, data: dnsMsg(t, 4, false, 0, "gone.example.org.", dnsmessage.TypeA)})
	// Garbage and server-side messages are ignored.
	tr.handle(dnsEvent{key: k, tsNs: 140 * ms, egress: true, data: []byte{1, 2, 3}})
	tr.handle(dnsEvent{key: k, tsNs: 140 * ms, egress: false, data: dnsMsg(t, 9, false, 0, "inbound.query.", dnsmessage.TypeA)})

	got := tr.flush(130*ms + uint64(dnsTimeout) + ms)[k]
	byName := map[string]int{}
	for i, s := range got {
		byName[s.Name] = i
	}
	if len(got) != 4 {
		t.Fatalf("got %d names, want 4: %v", len(got), got)
	}

	cart := got[byName["cart.shop.svc.cluster.local"]]
	if cart.Qtype != "A" || cart.Queries != 1 || cart.Noerror != 1 || cart.LatencyNsSum != 3*ms || cart.LatencyBuckets[1] != 1 || cart.SearchMiss {
		t.Errorf("cart: %+v", cart)
	}
	miss := got[byName["api.example.com.shop.svc.cluster.local"]]
	if miss.Nxdomain != 1 || !miss.SearchMiss || miss.Qtype != "AAAA" {
		t.Errorf("search miss: %+v", miss)
	}
	flaky := got[byName["flaky.example.org"]]
	if flaky.Servfail != 1 || flaky.LatencyNsMax != 200*ms || flaky.LatencyBuckets[4] != 1 {
		t.Errorf("servfail: %+v", flaky)
	}
	gone := got[byName["gone.example.org"]]
	if gone.Queries != 1 || gone.Timeouts != 1 {
		t.Errorf("timeout: %+v", gone)
	}

	// Flushed: the next interval starts empty and the timed-out query is gone.
	if again := tr.flush(10 * uint64(time.Second)); len(again) != 0 {
		t.Errorf("stats not reset: %v", again)
	}
}

func TestDNSNameCap(t *testing.T) {
	tr := newDNSTracker()
	k := flowKey{CgroupID: 1}
	for i := 0; i < maxNamesPerFlow+10; i++ {
		name := dnsmessage.MustNewName("n" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".example.")
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: uint16(i)})
		b.StartQuestions()
		b.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		msg, _ := b.Finish()
		tr.handle(dnsEvent{key: k, tsNs: 1, egress: true, data: msg})
	}
	got := tr.flush(2)[k]
	if len(got) != maxNamesPerFlow+1 {
		t.Fatalf("got %d entries, want %d (cap + overflow)", len(got), maxNamesPerFlow+1)
	}
}

func TestIsSearchExpansion(t *testing.T) {
	cases := map[string]bool{
		"api.example.com.shop.svc.cluster.local":                     true,
		"api.example.com.svc.cluster.local":                          true,
		"api.example.com.cluster.local":                              true,
		"postgres.payments.svc.cluster.local.shop.svc.cluster.local": true,
		"cart.shop.svc.cluster.local":                                false, // a real Service lookup
		"carts.svc.cluster.local":                                    false,
		"carts.cluster.local":                                        false,
		"api.example.com":                                            false,
	}
	for name, want := range cases {
		if got := isSearchExpansion(name); got != want {
			t.Errorf("isSearchExpansion(%q) = %v, want %v", name, got, want)
		}
	}
}
