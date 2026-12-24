#include "sbf_upgrade.h"
#include <string.h>

bool sbf_upgrade_source(const sbf_setup_t *identity)
{
    return identity->serial[0] && !strcmp(identity->product, "mosaic-G5 P3") &&
           !strcmp(identity->version, "1.0.0");
}

bool sbf_upgrade_verified(const sbf_setup_t *before, const sbf_setup_t *after)
{
    return sbf_upgrade_source(before) && !strcmp(before->serial, after->serial) &&
           !strcmp(before->product, after->product) && !strcmp(after->version, "1.1.0");
}

// Reference guide §1.20. The 200 seconds limit the wait for the transfer
// to start or resume. At 115200 baud the full transfer itself takes longer.
static bool ready(const sbf_upgrade_io_t *io)
{
    static const char prompt[] = "Ready for SUF download";
    const int64_t until = io->now_ms() + 45000;
    size_t matched = 0;
    uint8_t bytes[256];
    while (io->now_ms() < until) {
        int n = io->read(bytes, sizeof bytes);
        if (n < 0) return false;
        for (int i = 0; i < n; ++i) {
            if (bytes[i] == prompt[matched]) ++matched;
            else matched = bytes[i] == prompt[0];
            if (matched == sizeof prompt - 1) return true;
        }
    }
    return false;
}

bool sbf_upgrade_transfer(const sbf_upgrade_io_t *io, const uint8_t *image, size_t length)
{
    static const uint8_t enter[] = "exeResetReceiver, Upgrade, none\r";
    if (!image || !length || !io->write(enter, sizeof enter - 1) ||
        !ready(io) || !io->binary_mode()) return false;
    const int64_t until = io->now_ms() + 600000;
    uint8_t progress[128];
    unsigned last = 0;
    for (size_t off = 0; off < length;) {
        if (io->now_ms() >= until) return false;
        size_t n = length - off < 512 ? length - off : 512;
        if (!io->write(image + off, n)) return false;
        off += n;
        // Drain progress. A command prompt or SBF sync during a transfer
        // means that the loader has gone away. Never restart mid-image.
        if (off < length && !(off % 4096)) {
            int got = io->read(progress, sizeof progress);
            if (got < 0) return false;
            for (int i = 0; i < got; ++i) {
                last = (last << 8) | progress[i];
                if (last == 0x4f4d323eu || (last & 0xffff) == 0x2440 ||
                    (last & 0xffffff) == 0x24523f) return false; // OM2>, $@, $R?
            }
        }
    }
    return true;
}
