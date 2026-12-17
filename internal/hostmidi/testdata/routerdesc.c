#include <stdio.h>
#include "usbfwd_logic.h"
int main(void) {
    emm_fwd_dev devs[2] = {
        { .slot = 0, .vid = 3, .pid = 4, .ncables = 3, .product = "H4MIDI-WC" },
        { .slot = 1, .vid = 1, .pid = 2, .ncables = 1, .product = "JT MINI" },
    };
    const emm_fwd_jack jacks[2] = { { .name = "DIN 1" }, { .name = "TRS OUT", .out_only = true } };
    static emm_fwd f; emm_fwd_build(&f, devs, 2, jacks, 2, (uint16_t)(1u << emm_fwd_slot_bit(0)));
    uint8_t b[2048]; size_t n = emm_fwd_descriptor(&f, b, sizeof b, 3, 10, 0x03, 0x83);
    for (int k = 0; k < f.n; k++) printf("S %d %s\n", 10 + k, f.cab[k].name);
    printf("D "); for (size_t i = 0; i < n; i++) printf("%02x", b[i]); printf("\n");
    return n == 0;
}
