// sbf_control: configuring a mosaic receiver's COM2 for the observer, and recovering it.
// I/O-free: the reading task feeds it reply lines, prompts and blocks, polls it for the next
// action (a command to write, a change to the ESP32 UART's CTS handling, the reset line) and
// carries the action out.
//
// Configuration is RAM-only and repeated whenever needed, like the u-blox path's: it is lost
// when the receiver restarts. Each command waits for its reply and the prompt that ends it
// (reference guide 3.1, 3.1.3):
//   scs, COM2, baud115200, bits8, No, bit1, RTS|CTS   hardware flow control (3.2, setCOMSettings)
//   sdio, COM2, CMD, SBF                               commands in, SBF out, nothing else
//   scst, usec500                                      receiver time within 0.5 ms of GNSS time
//   spps, , , , , , 100                                a 100 ms pulse, long enough for the PPS lamps;
//                                                      every other xPPS setting stays as the receiver has it
//   sso, Res1, COM2, PVTGeodetic+ReceiverTime+MeasEpoch+SatVisibility+ReceiverStatus+RFStatus, sec1
//   sso, Res2, COM2, ReceiverSetup, sec60              identity at its renewal rate
//   sso, Res3, COM2, ..., sec1                         one non-flexible page type per command
//   sso, Res1 additions: ChannelStatus and DOP at 1 Hz
//   sso, Res4: OutputLink, QualityInd, MeasExtra and GALAuthStatus every 5 s
//   esoc, COM2, ReceiverSetup                          immediate identity, repeat if overdue
//   gst                                                the constellations it may track
// The receiver never saves Res1 through Res4 and resets them at boot, so the observer's
// output never lands in a saved configuration or in a stream someone set up on another port.
//
// Signals. A mosaic-G5 starts with a third of its signals off (GPS L1C, GLONASS L2P and L3,
// Galileo E5 AltBOC, SBAS L5, BeiDou B2b, QZSS L6, L1C, L1S and L1C/B), and an observer is there
// to hear everything its receiver can. After sdio the observer asks which signals are tracked
// and adds each one that is missing, a command apiece:
//   gnt                                                the signals it tracks (3.2, getSignalTracking)
//   snt, +GPSL1C                                       one signal added to that list (3.1 for the "+")
// setSignalTracking stops and restarts every tracking loop, so it is sent only for a signal
// that is not on. A configuration repeated on a receiver that kept its settings (the ESP32
// restarted, or COM2 fell silent) finds them all on and sends none: the receiver keeps every
// satellite it has. One name per command, so that a name a receiver does not accept costs
// only that signal: a refused command changes nothing. A signal refused, or accepted and still
// not in the list, is not asked for again until the ESP32 restarts.
//
// Elevation masks. A mosaic-G5 tracks no satellite below 5 degrees, and the far-away ones an
// observer is there to hear sit just above the horizon. The receiver has two masks (3.2,
// setElevationMask): below the tracking mask a satellite is not tracked, measured or read at
// all; below the PVT mask it is tracked and kept out of the position, the time and the pulse.
// The observer wants the first at the horizon and the second well above it, where signals are
// least reflected and delayed:
//   gem, Tracking                                      the tracking mask
//   sem, Tracking, 0                                   sent only when it is not 0 degrees
//   gem, PVT                                           the PVT mask
//   sem, PVT, 10                                       sent only when it is not 10 degrees
// Each mask is read first and set only when it differs, so a repeated configuration sends the
// receiver nothing. One it refuses, or takes and does not change, is not asked for again until
// the ESP32 restarts. SBAS satellites are outside the tracking mask whatever it is.
//
// The receiver starts with flow control off, and its RTS output is then of no meaning, so the
// ESP32 honors CTS only after the receiver has confirmed RTS|CTS, and stops before every new
// configuration. Its own RTS runs throughout. A command that gets no reply is retried after the
// escape sequence (ten S and a CR), which returns a port to command input. A configuration
// that never gets a reply, or SBF that stops for 30 s and cannot be configured again, ends in a
// reset pulse on the board's reset line: at most once per 10 minutes, 500 ms long, then a boot wait.
#ifndef NVF_SBF_CONTROL_H
#define NVF_SBF_CONTROL_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define SBF_CONTROL_REPLY_MS          3000
#define SBF_CONTROL_ESCAPE_MS         2000
#define SBF_CONTROL_TRIES             3
#define SBF_CONTROL_SETUP_MS          75000
#define SBF_CONTROL_SILENCE_MS        30000
#define SBF_CONTROL_RETRY_MS          30000
#define SBF_CONTROL_STARTUP_MS        3000
#define SBF_CONTROL_RESET_HOLD_MS     500
#define SBF_CONTROL_BOOT_MS           10000
#define SBF_CONTROL_RESET_INTERVAL_MS (10 * 60 * 1000)
// The elevation masks the observer sets, in degrees, and their index in sbf_control_t.mask.
#define SBF_CONTROL_TRACKING_MASK_DEG 0
#define SBF_CONTROL_PVT_MASK_DEG      10
enum { SBF_MASK_TRACKING, SBF_MASK_PVT, SBF_MASKS };

typedef enum {
    SBF_ACTION_NONE,
    SBF_ACTION_SEND,      // write text, a command line or the escape sequence
    SBF_ACTION_CTS_ON,    // the receiver confirmed RTS|CTS: honor CTS
    SBF_ACTION_CTS_OFF,   // stop honoring CTS until it confirms again
    SBF_ACTION_RESET_ON,  // hold the receiver in reset
    SBF_ACTION_RESET_OFF, // release it
} sbf_action_kind_t;
typedef struct {
    sbf_action_kind_t kind;
    const char *text; // SEND only, NUL-terminated
} sbf_action_t;

typedef enum {
    SBF_CONTROL_STARTING,    // waiting for the receiver to come up
    SBF_CONTROL_CONFIGURING,
    SBF_CONTROL_RUNNING,     // configured, SBF arriving
    SBF_CONTROL_WAITING,     // a configuration failed and no reset is due; retrying later
    SBF_CONTROL_RESETTING,   // reset held
} sbf_control_state_t;

typedef struct {
    sbf_control_state_t state;
    bool reset_available;
    unsigned step, tries;
    bool sent, escaping, escape_next, reply_ok, reply_error, prompt;
    bool cts, cts_off_due, cts_on_due;
    int64_t deadline;
    int64_t last_block_ms, setup_due_ms;
    bool reset_ever;
    int64_t last_reset_ms;
    bool uptime_known;
    uint32_t uptime_s;
    bool collecting;
    uint8_t collected;
    bool supported_known;
    uint8_t supported; // UBX gnssId bits the receiver may track (gst)
    // Signal tracking, as masks of signal numbers (sbf.h): what the receiver's last list named,
    // what the latest configuration added to it, and what was asked for since the ESP32
    // started and not given.
    bool signals_known;
    uint64_t signals, signals_added, signals_refused;
    uint64_t listed;  // the list being read from a reply
    bool adding;      // the command out is command[], one signal's snt
    uint8_t add;      // that signal's number
    // Elevation masks in degrees, as the receiver last gave each (masks_known has its bit), with
    // what one was before the latest configuration set it (masks_set) and those asked for since
    // the ESP32 started and not given (masks_refused). All three are bits by mask index.
    int8_t mask[SBF_MASKS], mask_before[SBF_MASKS];
    uint8_t masks_known, masks_set, masks_refused;
    bool mask_read;   // the reply being read gave a mask
    bool masking;     // the command out is command[], one mask's sem
    uint8_t mask_out; // that mask's index
    char command[32];
    unsigned configurations, resets, command_errors;
} sbf_control_t;

void sbf_control_init(sbf_control_t *c, bool reset_available, int64_t now_ms);
void sbf_control_line(sbf_control_t *c, const char *line);
void sbf_control_prompt(sbf_control_t *c);
void sbf_control_block(sbf_control_t *c, const uint8_t *block, size_t length, int64_t now_ms);
sbf_action_t sbf_control_poll(sbf_control_t *c, int64_t now_ms);
// The command list, for logs and tests.
size_t sbf_control_commands(const char *const **list);
// Whether a block is one of those the commands request, which the observer forwards to the
// collector whole (GNF1 SBF record format 1). Anything else that reaches COM2 stays local.
bool sbf_control_forwarded(uint16_t number);
// gst's satellite list ("G01+...+R24+E36+...") as a UBX gnssId mask; 0 when it names none.
uint8_t sbf_control_constellations(const char *text);
// The signals a line of gnt's or snt's reply names ("SignalTracking, GPSL1CA+GPSL2PY+..."), as
// a mask of signal numbers; 0 when it names none.
uint64_t sbf_control_signals(const char *text);
// Every signal the observer wants tracked: all that setSignalTracking names on a mosaic-G5.
uint64_t sbf_control_wanted(void);
// The mask a line of gem's or sem's reply gives ("ElevationMask, Tracking, 5"): its index and
// its degrees. False for any other line and for a value outside -90..90.
bool sbf_control_mask(const char *text, unsigned *index, int *degrees);
#endif
