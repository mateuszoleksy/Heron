// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
//
// Heron flow accounting.
//
// Attached as cgroup_skb ingress/egress on the root cgroup v2, so it sees every
// socket packet on the node together with the owning cgroup id. Only cgroups
// registered in pod_cgroups (i.e. pod containers) are accounted.
//
// Besides bytes/packets it records TCP health without any tracepoints:
//   - retransmits, segments and smoothed RTT from bpf_tcp_sock()
//   - resets from the RST flag, in both directions
//   - connect latency from our SYN to the peer's SYN-ACK
//   - refused connects: a RST received while our SYN is outstanding
//
// Counters only ever grow; userspace computes per-interval deltas.

#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#define IPPROTO_TCP 6
#define IPPROTO_UDP 17

#define TCP_FLAG_SYN 0x02
#define TCP_FLAG_RST 0x04
#define TCP_FLAG_ACK 0x10

#define MAX_FLOWS 65536
#define MAX_POD_CGROUPS 8192
#define MAX_PENDING_CONNECTS 16384

#define DNS_PORT 53
#define DNS_CAPTURE 256 // header + question; answers are not needed
#define UDP_HDR_LEN 8

struct flow_key {
	__u64 cgroup_id;       // local pod container cgroup
	__u8 local_addr[16];   // IPv4-mapped IPv6
	__u8 remote_addr[16];
	__u16 local_port;      // host byte order
	__u16 remote_port;
	__u8 proto;
	__u8 _pad[3];
};

struct flow_stats {
	__u64 tx_bytes;
	__u64 rx_bytes;
	__u64 tx_packets;
	__u64 rx_packets;
	__u64 first_seen_ns;
	__u64 last_seen_ns;
	__u64 connect_ns_sum;   // sum of SYN -> SYN-ACK latencies
	__u32 connects;         // handshakes we initiated that got a SYN-ACK
	__u32 connect_refused;  // RST received while our SYN was outstanding
	__u32 resets_sent;
	__u32 resets_received;
	// Latest per-socket values from bpf_tcp_sock(); cumulative for the
	// socket's lifetime, only ever raised here.
	__u32 total_retrans;
	__u32 segs_out;
	__u32 segs_in;
	__u32 data_segs_out;
	__u32 srtt_us;          // gauge
	__u32 _pad;
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, MAX_POD_CGROUPS);
	__type(key, __u64);   // cgroup id
	__type(value, __u8);  // reserved for flags
} pod_cgroups SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, MAX_FLOWS);
	__type(key, struct flow_key);
	__type(value, struct flow_stats);
} flows SEC(".maps");

// Outstanding connects: time our first SYN left. Userspace sweeps entries
// that never got an answer and reports them as connect timeouts.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, MAX_PENDING_CONNECTS);
	__type(key, struct flow_key);
	__type(value, __u64);
} syn_start SEC(".maps");

// Set from userspace before load (--dns=false turns DNS capture off).
const volatile __u8 capture_dns = 1;

// A DNS message seen from the client side: a query leaving a pod or the
// answer coming back. Parsed in userspace.
struct dns_event {
	struct flow_key key;
	__u64 ts_ns;
	__u16 len;     // bytes captured in data
	__u8 egress;   // 1 = query out, 0 = response in
	__u8 _pad[5];
	__u8 data[DNS_CAPTURE];
};

struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, 256 * 1024);
} dns_events SEC(".maps");

// Keeps dns_event in BTF so bpf2go can generate its Go type.
const struct dns_event *unused_dns_event __attribute__((unused));

static __always_inline void ipv4_mapped(__u8 dst[16], __u32 addr)
{
	__builtin_memset(dst, 0, 10);
	dst[10] = 0xff;
	dst[11] = 0xff;
	__builtin_memcpy(dst + 12, &addr, 4);
}

static __always_inline int ipv6_is_loopback(const __u8 a[16])
{
	__u64 hi, lo;
	__builtin_memcpy(&hi, a, 8);
	__builtin_memcpy(&lo, a + 8, 8);
	return hi == 0 && lo == bpf_cpu_to_be64(1);
}

static __always_inline void raise(__u32 *dst, __u32 v)
{
	if (v > *dst)
		*dst = v;
}

static __always_inline void tcp_sock_sample(struct __sk_buff *skb, struct flow_stats *st)
{
	struct bpf_sock *sk = skb->sk;
	if (!sk)
		return;
	sk = bpf_sk_fullsock(sk);
	if (!sk)
		return;
	struct bpf_tcp_sock *tp = bpf_tcp_sock(sk);
	if (!tp)
		return;
	raise(&st->total_retrans, tp->total_retrans);
	raise(&st->segs_out, tp->segs_out);
	raise(&st->segs_in, tp->segs_in);
	raise(&st->data_segs_out, tp->data_segs_out);
	if (tp->srtt_us)
		st->srtt_us = tp->srtt_us >> 3;
}

static __always_inline void tcp_flags(struct flow_key *key, struct flow_stats *st,
				      __u8 flags, int egress, __u64 now)
{
	if (egress) {
		if ((flags & TCP_FLAG_SYN) && !(flags & TCP_FLAG_ACK))
			bpf_map_update_elem(&syn_start, key, &now, BPF_NOEXIST);
		if (flags & TCP_FLAG_RST)
			__sync_fetch_and_add(&st->resets_sent, 1);
		return;
	}

	if ((flags & TCP_FLAG_SYN) && (flags & TCP_FLAG_ACK)) {
		__u64 *start = bpf_map_lookup_elem(&syn_start, key);
		if (start) {
			__sync_fetch_and_add(&st->connects, 1);
			__sync_fetch_and_add(&st->connect_ns_sum, now - *start);
			bpf_map_delete_elem(&syn_start, key);
		}
	}
	if (flags & TCP_FLAG_RST) {
		__sync_fetch_and_add(&st->resets_received, 1);
		if (bpf_map_lookup_elem(&syn_start, key)) {
			__sync_fetch_and_add(&st->connect_refused, 1);
			bpf_map_delete_elem(&syn_start, key);
		}
	}
}

static __always_inline void capture_dns_msg(struct __sk_buff *skb, struct flow_key *key,
					    __u32 l4_off, int egress, __u64 now)
{
	__u32 off = l4_off + UDP_HDR_LEN;
	if (skb->len <= off)
		return;
	__u32 n = skb->len - off;
	if (n > DNS_CAPTURE)
		n = DNS_CAPTURE;
	if (n < 12) // shorter than a DNS header
		return;

	struct dns_event *e = bpf_ringbuf_reserve(&dns_events, sizeof(*e), 0);
	if (!e)
		return; // buffer full: drop rather than slow the packet path
	if (bpf_skb_load_bytes(skb, off, e->data, n) < 0) {
		bpf_ringbuf_discard(e, 0);
		return;
	}
	__builtin_memcpy(&e->key, key, sizeof(*key));
	e->ts_ns = now;
	e->len = n;
	e->egress = egress;
	bpf_ringbuf_submit(e, 0);
}

static __always_inline int account(struct __sk_buff *skb, int egress)
{
	__u64 cgid = bpf_skb_cgroup_id(skb);
	if (!bpf_map_lookup_elem(&pod_cgroups, &cgid))
		return 1;

	struct flow_key key;
	__builtin_memset(&key, 0, sizeof(key));
	key.cgroup_id = cgid;

	// For cgroup_skb, skb data starts at the network header.
	__u8 vihl;
	if (bpf_skb_load_bytes(skb, 0, &vihl, 1) < 0)
		return 1;

	__u8 src[16], dst[16];
	__u32 l4_off = 0;
	int has_ports = 1;

	if ((vihl >> 4) == 4) {
		__u8 proto;
		__u16 frag;
		__u32 addrs[2];
		if (bpf_skb_load_bytes(skb, 9, &proto, 1) < 0 ||
		    bpf_skb_load_bytes(skb, 6, &frag, 2) < 0 ||
		    bpf_skb_load_bytes(skb, 12, addrs, 8) < 0)
			return 1;
		// Loopback (e.g. app <-> sidecar) never leaves the pod.
		if ((bpf_ntohl(addrs[0]) >> 24) == 127 || (bpf_ntohl(addrs[1]) >> 24) == 127)
			return 1;
		key.proto = proto;
		l4_off = (vihl & 0x0f) * 4;
		ipv4_mapped(src, addrs[0]);
		ipv4_mapped(dst, addrs[1]);
		// Non-first fragments carry no L4 header.
		if (bpf_ntohs(frag) & 0x1fff)
			has_ports = 0;
	} else if ((vihl >> 4) == 6) {
		__u8 nexthdr;
		if (bpf_skb_load_bytes(skb, 6, &nexthdr, 1) < 0 ||
		    bpf_skb_load_bytes(skb, 8, src, 16) < 0 ||
		    bpf_skb_load_bytes(skb, 24, dst, 16) < 0)
			return 1;
		if (ipv6_is_loopback(src) || ipv6_is_loopback(dst))
			return 1;
		key.proto = nexthdr; // extension headers are not walked (MVP)
		l4_off = 40;
	} else {
		return 1;
	}

	__u16 sport = 0, dport = 0;
	__u8 flags = 0;
	if (has_ports && (key.proto == IPPROTO_TCP || key.proto == IPPROTO_UDP)) {
		__u16 ports[2];
		if (bpf_skb_load_bytes(skb, l4_off, ports, 4) == 0) {
			sport = bpf_ntohs(ports[0]);
			dport = bpf_ntohs(ports[1]);
		}
		if (key.proto == IPPROTO_TCP)
			bpf_skb_load_bytes(skb, l4_off + 13, &flags, 1);
	}

	if (egress) {
		__builtin_memcpy(key.local_addr, src, 16);
		__builtin_memcpy(key.remote_addr, dst, 16);
		key.local_port = sport;
		key.remote_port = dport;
	} else {
		__builtin_memcpy(key.local_addr, dst, 16);
		__builtin_memcpy(key.remote_addr, src, 16);
		key.local_port = dport;
		key.remote_port = sport;
	}

	__u64 now = bpf_ktime_get_ns();
	struct flow_stats *st = bpf_map_lookup_elem(&flows, &key);
	if (!st) {
		struct flow_stats init;
		__builtin_memset(&init, 0, sizeof(init));
		init.first_seen_ns = now;
		bpf_map_update_elem(&flows, &key, &init, BPF_NOEXIST);
		st = bpf_map_lookup_elem(&flows, &key);
		if (!st)
			return 1;
	}

	if (egress) {
		__sync_fetch_and_add(&st->tx_bytes, skb->len);
		__sync_fetch_and_add(&st->tx_packets, 1);
	} else {
		__sync_fetch_and_add(&st->rx_bytes, skb->len);
		__sync_fetch_and_add(&st->rx_packets, 1);
	}
	st->last_seen_ns = now;

	if (key.proto == IPPROTO_TCP) {
		tcp_flags(&key, st, flags, egress, now);
		tcp_sock_sample(skb, st);
	}
	// remote_port is the server port in both directions, so this captures
	// only the client side: our queries out and their answers in.
	if (capture_dns && has_ports && key.proto == IPPROTO_UDP && key.remote_port == DNS_PORT)
		capture_dns_msg(skb, &key, l4_off, egress, now);
	return 1; // never drop: observe only
}

SEC("cgroup_skb/egress")
int heron_egress(struct __sk_buff *skb)
{
	return account(skb, 1);
}

SEC("cgroup_skb/ingress")
int heron_ingress(struct __sk_buff *skb)
{
	return account(skb, 0);
}

char _license[] SEC("license") = "Dual BSD/GPL";
