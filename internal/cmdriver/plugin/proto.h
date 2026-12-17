// The messages between emmterm and its CoreMIDI driver: SysEx over two hidden
// ports of the driver. The Go side is ../../vport/driver_proto.go.
//
//   F0 7D 45 4D  version  op  request(4)  ...  F7
//
//   HELLO  (nothing)
//   OPEN   source ID(5)  destination ID(5)  name (each byte as two nibbles, high first)
//   reply  op is the request's with bit 6 set, then
//          status(1)  feed ID(5)  back ID(5)  source ID(5)  destination ID(5)
//
// Numbers are in groups of seven bits, highest first. Any application can send
// to the hidden port if it looks hard enough, and this runs inside the Mac's MIDI
// server, so nothing here trusts what comes in. No CoreMIDI in this file: it is
// tested on its own (proto_test.c).
#ifndef EMMTERM_PROTO_H
#define EMMTERM_PROTO_H
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#define PROTO_VERSION 1
#define CTL_SRC_UID 0x454D4D01 // "EMM" 1: the port replies come from
#define CTL_DST_UID 0x454D4D02 //          the port requests go to
enum { OP_HELLO = 1, OP_OPEN = 2, OP_REPLY = 0x40 };
enum { ST_OK = 0, ST_VERSION = 1, ST_BUSY = 2, ST_FULL = 3, ST_FAILED = 4 };

#define NAME_MAX_BYTES 512
#define MSG_MAX (20 + 2 * NAME_MAX_BYTES + 1)
#define REPLY_LEN 32

typedef struct {
	uint8_t version, op;
	uint32_t req;
	int32_t src_uid, dst_uid;
	char name[NAME_MAX_BYTES + 1];
} request;

static inline void put7(uint8_t *p, int n, uint32_t v) { while (n--) { p[n] = v & 0x7F; v >>= 7; } }
static inline uint32_t get7(const uint8_t *p, int n) { uint32_t v = 0; while (n--) v = v << 7 | *p++; return v; }

// parse_request reads one whole SysEx (F0 to F7). Returns 0 if it is not a
// request. One of another version is returned with only version, op and req set.
static inline int parse_request(const uint8_t *m, size_t n, request *r) {
	static const uint8_t head[4] = {0xF0, 0x7D, 0x45, 0x4D};
	memset(r, 0, sizeof *r);
	if (n < 11 || n > MSG_MAX || memcmp(m, head, 4) || m[n - 1] != 0xF7) return 0;
	for (size_t i = 1; i < n - 1; i++) if (m[i] & 0x80) return 0;
	r->version = m[4];
	r->op = m[5];
	r->req = get7(m + 6, 4);
	if (r->version != PROTO_VERSION || r->op == OP_HELLO) return !(r->op & OP_REPLY);
	if (r->op != OP_OPEN || n < 23 || (n - 21) % 2) return 0;
	r->src_uid = (int32_t)get7(m + 10, 5);
	r->dst_uid = (int32_t)get7(m + 15, 5);
	size_t len = (n - 21) / 2;
	for (size_t i = 0; i < len; i++) {
		uint8_t h = m[20 + 2 * i], l = m[21 + 2 * i];
		if (h > 15 || l > 15 || !(h | l)) return 0; // (no NUL in a name)
		r->name[i] = (char)(h << 4 | l);
	}
	return 1;
}

static inline void build_reply(uint8_t out[REPLY_LEN], const request *r, int status, int32_t feed, int32_t back, int32_t src, int32_t dst) {
	const uint8_t head[6] = {0xF0, 0x7D, 0x45, 0x4D, PROTO_VERSION, (uint8_t)((r->op & 0x3F) | OP_REPLY)};
	memcpy(out, head, 6);
	put7(out + 6, 4, r->req);
	out[10] = (uint8_t)status;
	put7(out + 11, 5, (uint32_t)feed);
	put7(out + 16, 5, (uint32_t)back);
	put7(out + 21, 5, (uint32_t)src);
	put7(out + 26, 5, (uint32_t)dst);
	out[31] = 0xF7;
}

// collector puts the SysEx of a byte stream together again.
typedef struct { uint8_t m[MSG_MAX]; size_t n; int on; } collector;

// collect takes one byte; it returns 1 when c->m[0..n) is a whole SysEx.
static inline int collect(collector *c, uint8_t b) {
	if (b >= 0xF8) return 0;
	if (b == 0xF0) { c->n = 0; c->on = 1; }
	if (!c->on) return 0;
	if (c->n == sizeof c->m || (b >= 0x80 && b != 0xF0 && b != 0xF7)) { c->on = 0; return 0; }
	c->m[c->n++] = b;
	if (b != 0xF7) return 0;
	c->on = 0;
	return 1;
}
#endif
