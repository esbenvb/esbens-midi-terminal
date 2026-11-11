/*
 * Reference side of the differential test in libasound_test.go.
 *
 * Reads a corpus on stdin and prints what the real libasound does with it, in a
 * line format the Go test produces for its own codec, so the two can be compared
 * line by line. Build: gcc -o libasound_diff libasound_diff.c -lasound
 *
 *   in:  enc <sysex chunk size> <hex bytes>
 *        dec <event type> <0|1: variable length> <24 hex digits: union> <hex sysex payload, or ->
 *   out: one "S" header line per input line, then
 *        E <type> <length flags> <24 hex digits: union>     a fixed-length event
 *        X <type> <length flags> <hex payload>              a variable-length event
 *        R <result>                                         decode: a count of bytes, or a negative errno
 *        B <hex bytes>                                      decode: the bytes
 *        .                                                  end of the input line
 */
#include <alsa/asoundlib.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int unhex(const char *s, unsigned char *out, size_t max) {
	size_t n = 0;
	if (s[0] == '-' && (s[1] == 0 || s[1] == '\n')) return 0;
	while (s[0] && s[1] && s[0] != '\n') {
		unsigned v;
		if (n >= max || sscanf(s, "%2x", &v) != 1) return -1;
		out[n++] = (unsigned char)v;
		s += 2;
	}
	return (int)n;
}

static void hex(const unsigned char *p, size_t n) {
	for (size_t i = 0; i < n; i++) printf("%02x", p[i]);
}

int main(void) {
	static char line[1 << 20];
	static unsigned char in[1 << 19], out[1 << 19];
	int idx = 0;
	snd_midi_event_t *dec = NULL;
	if (snd_midi_event_new(sizeof out, &dec) < 0) return 2;
	snd_midi_event_no_status(dec, 1);

	while (fgets(line, sizeof line, stdin)) {
		printf("S %d\n", idx++);
		if (!strncmp(line, "enc ", 4)) {
			unsigned chunk;
			int off = 0;
			if (sscanf(line + 4, "%u%n", &chunk, &off) != 1) return 3;
			int n = unhex(line + 4 + off + 1, in, sizeof in);
			if (n < 0) return 3;
			snd_midi_event_t *enc = NULL;
			if (snd_midi_event_new(chunk, &enc) < 0) return 2;
			int pos = 0;
			while (pos < n) {
				snd_seq_event_t ev;
				memset(&ev, 0, sizeof ev);
				long used = snd_midi_event_encode(enc, in + pos, n - pos, &ev);
				if (used < 0) { printf("E error %ld\n", used); break; }
				pos += (int)used;
				if (ev.type == SND_SEQ_EVENT_NONE) continue;
				unsigned lf = ev.flags & SND_SEQ_EVENT_LENGTH_MASK;
				if (lf == SND_SEQ_EVENT_LENGTH_VARIABLE) {
					printf("X %u %u ", ev.type, lf >> 2);
					hex(ev.data.ext.ptr, ev.data.ext.len);
					printf("\n");
				} else {
					printf("E %u %u ", ev.type, lf >> 2);
					hex((unsigned char *)&ev.data, sizeof ev.data);
					printf("\n");
				}
			}
			snd_midi_event_free(enc);
		} else if (!strncmp(line, "dec ", 4)) {
			unsigned type, var;
			char u[64], p[1 << 20];
			if (sscanf(line + 4, "%u %u %63s %1048575s", &type, &var, u, p) != 4) return 3;
			snd_seq_event_t ev;
			memset(&ev, 0, sizeof ev);
			ev.type = type;
			unsigned char un[12];
			if (unhex(u, un, sizeof un) != 12) return 3;
			if (var) {
				int n = unhex(p, in, sizeof in);
				if (n < 0) return 3;
				ev.flags = SND_SEQ_EVENT_LENGTH_VARIABLE;
				ev.data.ext.len = n;
				ev.data.ext.ptr = in;
			} else {
				memcpy(&ev.data, un, sizeof un);
			}
			long r = snd_midi_event_decode(dec, out, sizeof out, &ev);
			printf("R %ld\nB ", r);
			if (r > 0) hex(out, r);
			printf("\n");
		}
		printf(".\n");
	}
	snd_midi_event_free(dec);
	return 0;
}
