/* Deterministic regression fix filesystem faults around the real feeder source. */
#define _POSIX_C_SOURCE 200809L
#define _DEFAULT_SOURCE
#define _DARWIN_C_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <errno.h>
#include <string.h>
#include <unistd.h>
#include <assert.h>
#include <sys/wait.h>
#include <pthread.h>
#include <zstd.h>
#include <openssl/ssl.h>
static int fail_seek, deny_unlink;
static int test_seek(FILE *f, off_t off, int whence) {
    if (fail_seek) { errno = EIO; return -1; }
    return fseeko(f, off, whence);
}
#define fseeko test_seek
#define SSL_write(ssl,buf,len) ((ssl) ? SSL_write(ssl,buf,len) : (len))
static FILE *fault_file;
static int fail_open, fail_read, reads, read_error;
static const char *fault_path;
static FILE *test_fopen(const char *, const char *);
static size_t test_fread(void *, size_t, size_t, FILE *);
static int test_ferror(FILE *);
static int test_unlink(const char *);
/* fail_mutex_init injects each documented pthread_mutex_init
 * failure code (EAGAIN out of locks, ENOMEM, EPERM) so spool_init's new
 * fail-closed path is exercised for the primary and every recovered spool. */
static int fail_mutex_init;
static int test_pthread_mutex_init(pthread_mutex_t *, const pthread_mutexattr_t *);
/* durability faults for the shutdown ring flush. Each is scoped to
 * the live spool WRITER (never the recovery reader), so a test can prove that a
 * failed write, a deferred stream error, a failed flush or a failed fsync all
 * produce a nonzero exit and an explicit incomplete-flush diagnostic. */
static int test_fflush(FILE *);
static int test_fsync(int);
static size_t test_fwrite(const void *, size_t, size_t, FILE *);
/* fail the zstd compressor's two allocations independently and
 * transiently. NAVFEEDER_TEST_FAIL_ZSTD_CTX / _BUF give the number of leading
 * connection attempts whose ZSTD_createCCtx / output-buffer allocation must fail,
 * so a test can prove the process survives the failures AND that a later
 * successful allocation replays the retained spool in order. */
static ZSTD_CCtx *test_ZSTD_createCCtx(void);
static size_t test_ZSTD_CStreamOutSize(void);
/* fail_link makes link() fail with that errno, the way FAT/exFAT (EPERM/EOPNOTSUPP)
 * and some overlay or NFS mounts (EXDEV/EMLINK) refuse hard links, so archive_spool's
 * rename fallback is exercised against the real recovery path. 0 = the real link. */
static int fail_link;
static int test_link(const char *, const char *);
static _Noreturn void test_exit(int);
#define _exit test_exit
#define link test_link
#define fopen test_fopen
#define fread test_fread
#define ferror test_ferror
#define unlink test_unlink
#define pthread_mutex_init test_pthread_mutex_init
#define fflush test_fflush
#define fsync test_fsync
#define fwrite test_fwrite
#define ZSTD_createCCtx test_ZSTD_createCCtx
#define ZSTD_CStreamOutSize test_ZSTD_CStreamOutSize
#define main navfeeder_main
#include "navfeeder.c"
#undef fseeko
#undef SSL_write
#undef main
#undef link
#undef fopen
#undef fread
#undef ferror
#undef unlink
#undef pthread_mutex_init
#undef fflush
#undef fsync
#undef fwrite
#undef _exit
/* Force a producer opportunity after the shutdown flush and before process exit.
 * A frozen spool cannot be entered; an unfenced one evicts a ring record that
 * was already flushed, leaving a duplicate sequence in the recovery file. */
static void *append_at_exit(void *unused) {
    (void)unused;
    int rc = pthread_mutex_trylock(&g_spool.mu);
    if (rc == EBUSY) return NULL;
    assert(rc == 0);
    pthread_mutex_unlock(&g_spool.mu);
    unsigned char data[RECORD_HDR] = {0};
    assert(spool_append(&g_spool, data, sizeof data));
    return NULL;
}
static _Noreturn void test_exit(int status) {
    if (getenv("NAVFEEDER_TEST_APPEND_AT_EXIT")) {
        pthread_t producer;
        assert(pthread_create(&producer, NULL, append_at_exit, NULL) == 0);
        assert(pthread_join(producer, NULL) == 0);
    }
    _exit(status);
}
static int test_link(const char *from, const char *to) {
    if (fail_link) { errno = fail_link; return -1; }
    return link(from, to);
}
/* g_spool is defined by navfeeder.c above, so these can scope faults to the
 * live spool writer and leave every other stream untouched. */
static int spool_writer(FILE *f) { return f && f == g_spool.disk_w; }
static int test_fflush(FILE *f) {
    if (spool_writer(f) && getenv("NAVFEEDER_TEST_FAIL_FFLUSH")) { errno = ENOSPC; return EOF; }
    return fflush(f);
}
static int test_fsync(int fd) {
    if (g_spool.disk_w && fd == fileno(g_spool.disk_w) && getenv("NAVFEEDER_TEST_FAIL_FSYNC")) {
        errno = EIO; return -1;
    }
    return fsync(fd);
}
static size_t test_fwrite(const void *p, size_t size, size_t n, FILE *f) {
    /* A short write is how a full disk actually presents to stdio. */
    if (spool_writer(f) && getenv("NAVFEEDER_TEST_SHORT_WRITE")) {
        if (n > 1) return fwrite(p, size, n / 2, f);
        return 0;
    }
    return fwrite(p, size, n, f);
}
#undef ZSTD_createCCtx
#undef ZSTD_CStreamOutSize
static int envfaults(const char *name) {
    const char *v = getenv(name);
    return v ? atoi(v) : 0;
}
static ZSTD_CCtx *test_ZSTD_createCCtx(void) {
    static int left = -1;
    if (left < 0) left = envfaults("NAVFEEDER_TEST_FAIL_ZSTD_CTX");
    if (left > 0) { left--; return NULL; }
    return ZSTD_createCCtx();
}
static size_t test_ZSTD_CStreamOutSize(void) {
    static int left = -1;
    if (left < 0) left = envfaults("NAVFEEDER_TEST_FAIL_ZSTD_BUF");
    /* SIZE_MAX makes the caller's malloc fail deterministically, exercising the
     * output-buffer half independently of the context half. */
    if (left > 0) { left--; return (size_t)-1; }
    return ZSTD_CStreamOutSize();
}
static int test_pthread_mutex_init(pthread_mutex_t *m, const pthread_mutexattr_t *a) {
    if (fail_mutex_init) { int e = fail_mutex_init; return e; }
    return pthread_mutex_init(m, a);
}
static FILE *test_fopen(const char *path, const char *mode) {
    if (fault_path && !strcmp(path, fault_path) && !strcmp(mode, "rb")) {
        if (fail_open) { errno = EACCES; return NULL; }
        fault_file = fopen(path, mode); reads = read_error = 0; return fault_file;
    }
    return fopen(path, mode);
}
static size_t test_fread(void *p, size_t size, size_t n, FILE *f) {
    if (f == fault_file && fail_read && ++reads == fail_read) {
        size_t got = fread(p, size, n / 2, f);
        read_error = 1; errno = EIO; return got;
    }
    return fread(p, size, n, f);
}
static int test_ferror(FILE *f) {
    if (spool_writer(f) && getenv("NAVFEEDER_TEST_DEFER_FERROR")) return 1;
    return (f == fault_file && read_error) || ferror(f);
}
static int test_unlink(const char *path) {
    if (deny_unlink) { errno = EACCES; return -1; }
    const char *keep = getenv("NAVFEEDER_TEST_KEEP_ACKED");
    if (keep && g_spool.disk_max_seq && !strcmp(keep, path)) { errno = EACCES; return -1; }
    return unlink(path);
}
static void fixture(const char *path, int malformed) {
    unsigned char hdr[SPOOL_HDR_LEN] = {0}, rec[12+RECORD_HDR] = {0};
    memcpy(hdr, SPOOL_MAGIC, 8); hdr[8] = 3; memcpy(hdr+9, "old", 3);
    FILE *f = fopen(path, "wb"); assert(f);
    assert(fwrite(hdr, 1, sizeof hdr, f) == sizeof hdr);
    for (int i = 1; i <= 3; i++) {
        be64(rec, malformed == 3 && i == 3 ? 1 : (uint64_t)i);
        be32(rec+8, malformed == 1 && i == 3 ? 0 : malformed == 2 && i == 3 ? GNF_RECORD+1 : RECORD_HDR);
        assert(fwrite(rec, 1, sizeof rec, f) == sizeof rec);
    }
    assert(!fclose(f));
}
static size_t bytes(const char *path, unsigned char *p) {
    FILE *f = fopen(path, "rb"); assert(f);
    size_t n = fread(p, 1, 1024, f); assert(!ferror(f)); fclose(f); return n;
}
static void check_preserved(const char *path, int expected) {
    unsigned char before[1024], after[1024]; size_t n = bytes(path, before);
    struct spool old; assert(spool_init(&old, 1, path, 4096) == 0);
    assert(spool_recover(&old) == expected);
    assert(bytes(path, after) == n && !memcmp(before, after, n));
    assert(!strcmp(g_session, "fresh"));
    free(old.ring); pthread_mutex_destroy(&old.mu);
}
/* spool_init used to return void and ignore pthread_mutex_init's
 * result, so an exhausted lock/memory budget produced a spool whose every later
 * lock, unlock and destroy ran against an uninitialized mutex -- undefined
 * behavior shared by the producer, consumer, ACK and shutdown threads. Each
 * documented failure code must now leave no usable object, release the ring, and
 * preserve every spool file byte-for-byte. */
static void spool_free_stack(struct spool *s);
static void mutex_init_faults(const char *path) {
    int codes[] = { EAGAIN, ENOMEM, EPERM, EBUSY };
    unsigned char before[1024], after[1024];
    size_t n = bytes(path, before);
    for (size_t i = 0; i < sizeof codes / sizeof *codes; i++) {
        fail_mutex_init = codes[i];

        /* A direct init must fail closed and publish nothing. */
        struct spool s;
        assert(spool_init(&s, 1, path, 4096) == -1);
        assert(s.ring == NULL);   /* the partial allocation was released */
        assert(s.mu_ready == 0);  /* so spool_free never destroys this mutex */
        assert(s.cap == 0 && s.path == NULL);
        spool_free_stack(&s);     /* must not touch the uninitialized mutex */

        /* Recovery must fail closed too: files untouched, disk append disabled. */
        struct spool current;
        fail_mutex_init = 0;
        assert(spool_init(&current, 1, strdup(path), 4096) == 0);
        fail_mutex_init = codes[i];
        spool_recover_all(&current);
        assert(current.disk_append_disabled == 1);
        assert(g_replays == NULL); /* no partially built spool was published */
        assert(bytes(path, after) == n && !memcmp(before, after, n));
        fail_mutex_init = 0;
        free(current.ring); pthread_mutex_destroy(&current.mu); free((void *)current.path);
    }
    fail_mutex_init = 0;
    assert(bytes(path, after) == n && !memcmp(before, after, n));
}

/* spool_free without the free(s): the fault cases above use stack objects. */
static void spool_free_stack(struct spool *s) {
    if (s->mu_ready) pthread_mutex_destroy(&s->mu);
    free(s->ring);
}

static void free_replays(void) {
    while (g_replays) { struct spool *next = g_replays->next; spool_free(g_replays); g_replays = next; }
}

/* A filesystem without hard links (FAT/exFAT SD cards and USB sticks, some overlay and
 * NFS mounts) fails link() with EPERM/EOPNOTSUPP, or EXDEV/EMLINK elsewhere. The prior
 * run's file must still be archived — by rename — and queued for replay, instead of
 * staying at <path> forever with the disk tier disabled on every start. The fallback
 * must never replace an archive that already exists. */
static void link_fallback(const char *path) {
    int codes[] = { EPERM, EOPNOTSUPP, ENOTSUP, EXDEV, EMLINK };
    char archived[PATH_MAX];
    snprintf(archived, sizeof archived, "%s.replay.old", path);
    for (size_t i = 0; i < sizeof codes / sizeof *codes; i++) {
        unsigned char before[1024], after[1024];
        unlink(archived);
        fixture(path, 0);
        size_t n = bytes(path, before);
        g_replays = NULL;
        struct spool current;
        assert(spool_init(&current, 1, strdup(path), 4096) == 0);
        fail_link = codes[i];
        spool_recover_all(&current);
        fail_link = 0;
        /* Renamed under the replay name, byte-identical, queued, and the disk tier stays on. */
        assert(g_replays && !g_replays->next && !strcmp(g_replays->session, "old") && g_replays->seq == 3);
        assert(!strcmp(g_replays->path, archived));
        assert(access(path, F_OK) != 0 && errno == ENOENT);
        assert(bytes(archived, after) == n && !memcmp(before, after, n));
        assert(current.disk_append_disabled == 0);
        free_replays();
        spool_free_stack(&current); free((void *)current.path);

        /* The archive now exists: a fresh file for the same session must be preserved,
         * never renamed over it, and recovery must fail closed exactly as the link path does. */
        fixture(path, 0);
        struct spool again;
        assert(spool_init(&again, 1, strdup(path), 4096) == 0);
        fail_link = codes[i];
        spool_recover_all(&again);
        fail_link = 0;
        assert(again.disk_append_disabled == 1);
        assert(access(path, F_OK) == 0);
        assert(bytes(archived, after) == n && !memcmp(before, after, n));
        assert(g_replays && !g_replays->next && !strcmp(g_replays->path, archived)); /* the scan still lists the archive */
        free_replays();
        spool_free_stack(&again); free((void *)again.path);
        assert(!unlink(path) && !unlink(archived));
    }
    fixture(path, 0);
}

/* one strict authority parser for --server and a TCP --source.
 * Both used to split at the LAST colon with no bracket awareness, so a standard
 * [v6]:port left brackets in the name given to getaddrinfo and an unbracketed
 * IPv6 literal silently lost its last hextet to the "port"; --source also copied
 * through a fixed 256-byte buffer with an unchecked snprintf, so an overlong
 * authority was truncated into a DIFFERENT endpoint. */
static void authority_matrix(void) {
    char host[NI_MAXHOST], port[16];
    const char *why;
    struct { const char *in, *host, *port; } good[] = {
        {"collector.example:5580", "collector.example", "5580"},
        {"192.0.2.10:5580",        "192.0.2.10",        "5580"},
        {"[2001:db8::1]:5580",     "2001:db8::1",       "5580"},  /* brackets stripped */
        {"[::1]:1",                "::1",               "1"},
        {"h:65535",                "h",                 "65535"},
    };
    for (size_t i = 0; i < sizeof good / sizeof *good; i++) {
        assert(parse_authority(good[i].in, host, sizeof host, port, sizeof port, &why) == 0);
        assert(!strcmp(host, good[i].host));
        assert(!strcmp(port, good[i].port));
    }
    const char *bad[] = {
        "",                     /* empty */
        "collector.example",    /* no port */
        ":5580",                /* empty host */
        "collector.example:",   /* empty port */
        "collector.example:0",  /* port 0 */
        "collector.example:65536",
        "collector.example:-1",
        "collector.example:80x",
        "2001:db8::1:5580",     /* ambiguous unbracketed IPv6 */
        "[2001:db8::1:5580",    /* unterminated bracket */
        "[2001:db8::1]5580",    /* missing ':' after ']' */
        "collector.example\r\nX: 1:5580", /* control characters */
        "collector\t.example:5580",
    };
    for (size_t i = 0; i < sizeof bad / sizeof *bad; i++) {
        assert(parse_authority(bad[i], host, sizeof host, port, sizeof port, &why) == -1);
        assert(why != NULL);
    }
    /* Truncation must be refused, never silently dialled as another endpoint. */
    char overlong[NI_MAXHOST + 32];
    memset(overlong, 'a', sizeof overlong - 1);
    overlong[sizeof overlong - 1] = 0;
    memcpy(overlong + sizeof overlong - 6, ":5580", 6);
    assert(parse_authority(overlong, host, sizeof host, port, sizeof port, &why) == -1);

    /* An IP literal must be recognized so SNI is omitted for it (RFC 6066 §3). */
    assert(numeric_host("192.0.2.10"));
    assert(numeric_host("::1"));
    assert(numeric_host("2001:db8::1"));
    assert(!numeric_host("collector.example"));
    assert(!numeric_host("192.0.2.10.example"));
}

static void replay_budget(const char *path) {
    for (unsigned mode = 0; mode < 4; mode++) {
        fixture(path,0);
        struct spool live, old;
        assert(!spool_init(&live,1,NULL,1000) && !spool_init(&old,1,path,0));
        assert(spool_recover(&old)==1);
        if (mode == 1) assert(!unlink(path));
        if (mode == 3) {
            struct disk_cursor cur = {.off=SPOOL_HDR_LEN};
            assert(!disk_stalled(&old,EIO,0,&cur));
            old.disk_stall_since -= REPLAY_RETIRE_STUCK_S;
            assert(disk_stalled(&old,EIO,0,&cur));
        } else {
            old.acked = old.seq;
            deny_unlink = mode == 2;
            disk_maybe_delete(&old);
            if (deny_unlink) {
                replay_retire_stuck(&old);
                old.retire_stuck_since -= REPLAY_RETIRE_STUCK_S;
                disk_maybe_delete(&old);
                replay_retire_stuck(&old);
                deny_unlink = 0;
            }
        }
        assert(!old.disk_max_seq && old.removed == (mode < 2));
        for (unsigned retained = 500; retained <= 1500; retained += 500) {
            live.retained_bytes = retained;
            release_reservation(&live,&old);
            uint64_t remaining = retained - (old.removed ? old.retained_bytes : 0);
            assert(live.retained_bytes == remaining);
            assert(disk_allowance(&live) == (remaining < 1000 ? 1000-remaining : 0));
        }
        if (!old.removed) assert(!unlink(path));
        spool_free_stack(&old);
        spool_free_stack(&live);
    }
}

static void stalled_scan(const char *path) {
    for (int mode = 0; mode < 4; mode++) {
        fixture(path, 0);
        assert(!spool_init(&g_spool, 2, path, 4096));
        assert(spool_recover(&g_spool) == 1);
        g_spool.disk_append_disabled = 0;
        struct tls_io io = {.mu = PTHREAD_MUTEX_INITIALIZER};
        struct conn c = {.io = &io, .spool = &g_spool};
        struct disk_cursor cursor = {0};
        uint64_t sent = 0;
        fail_read = 3;
        assert(disk_drain(&g_spool, &c, &sent, &cursor) == 1);
        assert(sent == 1 && accept_ack(&c, 1));
        fail_read = mode == 1 ? 2 : 0;
        fail_seek = mode == 2;
        if (mode == 3) assert(!truncate(path, SPOOL_HDR_LEN+12+RECORD_HDR+15));
        if (!mode) {
            assert(disk_drain(&g_spool, &c, &sent, &cursor) == 2);
            assert(sent == 3 && !g_spool.disk_stall_since);
        } else {
            assert(!disk_drain(&g_spool, &c, &sent, &cursor));
            assert(g_spool.disk_max_seq == 3 && g_spool.disk_stall_since);
            g_spool.disk_stall_since -= REPLAY_RETIRE_STUCK_S;
            assert(!disk_drain(&g_spool, &c, &sent, &cursor));
            fail_read = fail_seek = 0;
            assert(!g_spool.disk_max_seq && g_spool.disk_append_disabled);
            unsigned char data[RECORD_HDR] = {0};
            assert(spool_append(&g_spool,data,sizeof data) == 4);
            assert(!send_data(&c,4,data,sizeof data) && accept_ack(&c,4));
            disk_maybe_delete(&g_spool);
            unsigned char before[1024],after[1024];
            size_t n = bytes(path,before);
            assert(n && spool_recover(&g_spool) == (mode == 3 ? -1 : 1));
            assert(bytes(path,after) == n && !memcmp(before,after,n));
            if (mode == 3) {
                char marker[PATH_MAX];
                assert(repair_marker(path,marker) && !unlink(marker));
            }
        }
        assert(!unlink(path));
        pthread_mutex_destroy(&io.mu);
        spool_free_stack(&g_spool);
    }
}

static void exclusive_owner(const char *path) {
    char alias[PATH_MAX], other[PATH_MAX], archive[PATH_MAX];
    snprintf(alias, sizeof alias, "%s.alias", path);
    snprintf(other, sizeof other, "%s.other", path);
    snprintf(archive, sizeof archive, "%s.replay.old", path);
    int owner = spool_owner(path);
    assert(owner >= 0);
    assert(!spool_init(&g_spool, 1, path, 4096));
    unsigned char record[RECORD_HDR] = {0};
    for (int i=0; i<4; i++) assert(spool_append(&g_spool,record,sizeof record));
    assert(g_spool.disk_w && g_spool.disk_max_seq == 3);
    unsigned char before[1024], after[1024];
    size_t n = bytes(path, before);
    assert(!symlink(path, alias));
    pid_t child = fork();
    assert(child >= 0);
    if (!child) {
        close(owner);
        assert(spool_owner(path) < 0 && spool_owner(alias) < 0);
        assert(spool_owner(other) >= 0);
        _Exit(0);
    }
    int status;
    assert(waitpid(child, &status, 0) == child && WIFEXITED(status) && !WEXITSTATUS(status));
    assert(bytes(path, after) == n && !memcmp(before, after, n));
    assert(!unlink(alias) && !link(path, alias));
    assert(spool_owner(alias) < 0 && !unlink(alias));
    assert(!fclose(g_spool.disk_w));
    free(g_spool.ring[g_spool.head].data);
    spool_free_stack(&g_spool);
    close(owner);
    // Startup before link, between link/unlink, and after unlink.
    for (int step = 0; step < 3; step++) {
        fixture(path, 0);
        n = bytes(path, before);
        if (step) assert(!link(path, archive));
        if (step == 2) assert(!unlink(path));
        owner = spool_owner(path);
        assert(owner >= 0);
        struct spool current;
        assert(!spool_init(&current, 1, path, 4096));
        spool_recover_all(&current);
        assert(g_replays && !g_replays->next && g_replays->seq == 3);
        assert(!strcmp(g_replays->session, "old") && !strcmp(current.session, "fresh"));
        assert(bytes(archive, after) == n && !memcmp(before, after, n));
        assert(spool_owner(path) < 0);
        free_replays();
        spool_free_stack(&current);
        assert(!unlink(archive));
        close(owner);
    }
}

static void ack_ceiling(void) {
    assert(spool_init(&g_spool, 128, NULL, 0) == 0);
    unsigned char data[RECORD_HDR] = {0};
    for (unsigned n = 1; n <= 110; n++) assert(spool_append(&g_spool, data, sizeof data) == n);
    struct tls_io io = {.mu = PTHREAD_MUTEX_INITIALIZER};
    struct conn c = {.io = &io, .spool = &g_spool, .sent = 99, .writing = 100};
    assert(accept_ack(&c, 100) && !spool_acked(&g_spool));
    finish_data(&c, 0);
    assert(accept_ack(&c, 99) && accept_ack(&c, 100));
    assert(!accept_ack(&c, 110) && spool_acked(&g_spool) == 100 && g_spool.count == 10);
    c.writing = 101;
    assert(accept_ack(&c, 101));
    finish_data(&c, -1);
    struct conn next = {.io = &io, .spool = &g_spool, .sent = spool_acked(&g_spool)};
    assert(!accept_ack(&next, 101) && next.sent == 100);
    struct frame frames[10];
    uint64_t disk;
    assert(spool_collect(&g_spool, next.sent, frames, 10, &disk) == 10);
    for (unsigned i = 0; i < 10; i++) {
        assert(frames[i].seq == i+101);
        next.writing = frames[i].seq;
        finish_data(&next, 0);
        free(frames[i].data);
    }
    assert(accept_ack(&next, 110) && !g_spool.count);
    pthread_mutex_destroy(&io.mu);
    spool_free_stack(&g_spool);
}

int main(int argc, char **argv) {
    if (argc > 1 && !strcmp(argv[1], "feeder")) return navfeeder_main(argc-1, argv+1);
    assert(argc == 2);
    char path[PATH_MAX]; snprintf(path, sizeof path, "%s/spool", argv[1]);
    strcpy(g_session, "fresh"); fault_path = path;
    authority_matrix();
    exclusive_owner(path);
    stalled_scan(path);
    replay_budget(path);
    ack_ceiling();
    fixture(path, 0);
    fail_open = 1; check_preserved(path, -1); fail_open = 0;
    int points[] = {1, 3, 4, 5};
    for (size_t i = 0; i < sizeof points/sizeof *points; i++) {
        fail_read = points[i]; check_preserved(path, -1);
    }
    fail_read = 0; read_error = 0;
    check_preserved(path, 1); /* retry after filesystem recovery */
    for (int bad = 1; bad <= 3; bad++) { fixture(path, bad); check_preserved(path, -1); }
    fixture(path, 0);
    assert(!truncate(path, SPOOL_HDR_LEN + 2*(12+RECORD_HDR) + 15));
    struct spool old; assert(spool_init(&old, 1, path, 4096) == 0);
    assert(spool_recover(&old) == 1 && old.seq == 2);
    unsigned char b[1024]; assert(bytes(path,b) == SPOOL_HDR_LEN + 2*(12+RECORD_HDR));
    assert(!strcmp(g_session, "fresh") && !strcmp(old.session, "old"));
    free(old.ring); pthread_mutex_destroy(&old.mu);
    /* A short current-format session header is uncertain, not disposable. */
    fixture(path,0); assert(!truncate(path, 20)); check_preserved(path,-1);
    /* Full migration on repeated restarts never changes an old payload's key. */
    fixture(path,0);
    link_fallback(path);
    mutex_init_faults(path);
    assert(spool_init(&g_spool, 1, path, 4096) == 0); spool_recover_all(&g_spool);
    assert(g_replays && !strcmp(g_replays->session,"old") && g_replays->seq == 3);
    unsigned char data[RECORD_HDR] = {0};
    assert(spool_append(&g_spool,data,sizeof data) == 1);
    assert(!strcmp(g_spool.session,"fresh"));
    assert(!spool_append(g_replays,data,sizeof data));
    puts("spool recovery faults, corruption, torn tail, mutex-init faults, link fallback, authority parsing, retry and session isolation PASS");
    return 0;
}
