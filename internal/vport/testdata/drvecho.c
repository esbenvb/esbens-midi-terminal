// Reads one request (hex) as the driver does, prints what it understood, and the driver's reply.
#include "proto.h"
#include <stdio.h>
int main(int argc, char **argv) {
	static collector c;
	request r;
	if (argc < 2) return 2;
	for (const char *p = argv[1]; *p; p += 2) {
		unsigned b;
		if (sscanf(p, "%2x", &b) != 1) return 2;
		if (!collect(&c, (uint8_t)b)) continue;
		if (!parse_request(c.m, c.n, &r)) return 3;
		uint8_t out[REPLY_LEN];
		build_reply(out, &r, ST_BUSY, -5, 0x7FFFFFFF, r.src_uid, r.dst_uid);
		for (int i = 0; i < REPLY_LEN; i++) printf("%02x", out[i]);
		printf(" %s", r.name);
		return 0;
	}
	return 4;
}
