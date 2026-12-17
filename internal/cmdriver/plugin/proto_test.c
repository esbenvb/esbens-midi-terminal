// Host test of proto.h: built and run by ../proto_test.go, with the sanitizers.
#include "proto.h"
#include <stdio.h>
#include <stdlib.h>
#define CHECK(x) do { if (!(x)) { printf("%s:%d: %s\n", __FILE__, __LINE__, #x); return 1; } } while (0)

static size_t open_msg(uint8_t *m, const char *name) {
	const uint8_t head[6] = {0xF0, 0x7D, 0x45, 0x4D, PROTO_VERSION, OP_OPEN};
	memcpy(m, head, 6);
	put7(m + 6, 4, 0x0ABCDEF);
	put7(m + 10, 5, 0x7FFFFFFE);
	put7(m + 15, 5, 12345);
	size_t n = 20;
	for (; *name; name++) { m[n++] = (uint8_t)*name >> 4; m[n++] = (uint8_t)*name & 15; }
	m[n++] = 0xF7;
	return n;
}

int main(void) {
	request r;
	uint8_t m[4096];
	size_t n = open_msg(m, "H4MIDI-WC \xC3\xA6 1");
	CHECK(parse_request(m, n, &r) && r.op == OP_OPEN && r.req == 0x0ABCDEF);
	CHECK(r.src_uid == 0x7FFFFFFE && r.dst_uid == 12345 && !strcmp(r.name, "H4MIDI-WC \xC3\xA6 1"));
	for (size_t k = 0; k < n; k++) parse_request(m, k, &r); // cut short anywhere: no reading past the end
	CHECK(!parse_request(m, n - 1, &r));
	m[4] = 9;
	CHECK(parse_request(m, n, &r) && r.version == 9 && !r.name[0]);
	CHECK(!parse_request(m, open_msg(m, ""), &r));

	char name[NAME_MAX_BYTES + 2];
	memset(name, 'x', sizeof name);
	name[NAME_MAX_BYTES] = 0;
	n = open_msg(m, name);
	CHECK(n == MSG_MAX && parse_request(m, n, &r) && strlen(r.name) == NAME_MAX_BYTES);
	name[NAME_MAX_BYTES] = 'x';
	name[NAME_MAX_BYTES + 1] = 0;
	CHECK(!parse_request(m, open_msg(m, name), &r));

	uint8_t out[REPLY_LEN];
	r.req = 77; r.op = OP_OPEN;
	build_reply(out, &r, ST_BUSY, -1, 1, 2, 0x7FFFFFFF);
	CHECK(out[5] == (OP_OPEN | OP_REPLY) && get7(out + 6, 4) == 77 && out[10] == ST_BUSY && out[31] == 0xF7);
	CHECK((int32_t)get7(out + 11, 5) == -1 && (int32_t)get7(out + 26, 5) == 0x7FFFFFFF);
	for (int i = 1; i < 31; i++) CHECK(out[i] < 0x80);
	CHECK(!parse_request(out, REPLY_LEN, &r)); // a reply is no request

	static collector c;
	srand(1);
	for (int i = 0; i < 3000000; i++) { // noise, rich in the bytes that matter
		int k = rand() % 400;
		uint8_t b = k == 0 ? 0xF0 : k == 1 ? 0xF7 : k == 2 ? 0x90 : k == 3 ? 0xF8 : (uint8_t)(rand() & 0x7F);
		if (collect(&c, b)) { CHECK(c.m[0] == 0xF0 && c.m[c.n - 1] == 0xF7); parse_request(c.m, c.n, &r); }
	}
	n = open_msg(m, "JT MINI");
	int got = 0;
	for (size_t i = 0; i < n; i++) { got += collect(&c, m[i]); CHECK(!collect(&c, 0xF8)); }
	CHECK(got == 1 && parse_request(c.m, c.n, &r) && !strcmp(r.name, "JT MINI"));
	return 0;
}
