#include <stdio.h>
#include "usbfwd_logic.h"
int main(void) {
    emm_fwd_dev devs[2] = {
        { .slot = 1, .vid = 1, .pid = 2, .ncables = 1, .names = { "JT MINI" } },
        { .slot = 0, .vid = 3, .pid = 4, .ncables = 3, .names = { "H4MIDI-WC 1", "H4MIDI-WC 2", "H4MIDI-WC 3" } },
    };
    const char din[1][EMM_FWD_NAME_LEN] = { "DIN 1" };
    static emm_fwd f; emm_fwd_build(&f, devs, 2, 1, din, 1u << 0);
    uint8_t b[2048]; size_t n = emm_fwd_descriptor(&f, b, sizeof b, 3, 10, 0x03, 0x83, 0x04, 0x84);
    for (int k = 0; k < f.n; k++) printf("S %d %s\n", 10 + k, f.cab[k].name);
    printf("D "); for (size_t i = 0; i < n; i++) printf("%02x", b[i]); printf("\n");
    return n == 0;
}
