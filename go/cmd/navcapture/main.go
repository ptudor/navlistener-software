// navcapture records the station's read-only receiver mirror in native format.
// The first byte is a frame boundary. Stop on corruption or loss instead of
// silently splicing a gap into a research capture.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
)

type summary struct {
	format                                             string
	frames, bytes, epochs, navigation, navic, qzss, l6 uint64
	code, phase, doppler, measured, verified           uint64
}

func (s summary) String() string {
	common := fmt.Sprintf("%s frames=%d bytes=%d", s.format, s.frames, s.bytes)
	if s.format == "SBF" {
		return fmt.Sprintf("%s MeasEpoch=%d with_code=%d verified_pages=%d NavIC=%d QZSS=%d L6=%d", common, s.epochs, s.measured, s.verified, s.navic, s.qzss, s.l6)
	}
	if s.format == "UBX" {
		return fmt.Sprintf("%s RAWX=%d code=%d phase=%d doppler=%d SFRBX=%d NavIC=%d QZSS=%d", common, s.epochs, s.code, s.phase, s.doppler, s.navigation, s.navic, s.qzss)
	}
	return common
}

// Count tracking indications. Leave every native field and validity flag
// intact, including observations that do not contribute to the summary.
func (s *summary) ubx(f []byte) error {
	var a, b byte
	for _, x := range f[2 : len(f)-2] {
		a += x
		b += a
	}
	if a != f[len(f)-2] || b != f[len(f)-1] {
		return errors.New("UBX checksum mismatch")
	}
	if f[2] != 2 {
		return nil
	}
	body := f[6 : len(f)-2]
	switch f[3] {
	case 0x13:
		if len(body) < 8 || len(body) != 8+4*int(body[4]) {
			return errors.New("invalid SFRBX word count")
		}
		s.navigation++
		switch body[0] {
		case 7:
			s.navic++
		case 5:
			s.qzss++
		}
	case 0x15:
		if len(body) < 16 || len(body) != 16+32*int(body[11]) {
			return errors.New("invalid RAWX measurement count")
		}
		s.epochs++
		if body[13] != 1 {
			break
		}
		for m := body[16:]; len(m) > 0; m = m[32:] {
			if m[30]&1 != 0 {
				s.code++
			}
			if m[30]&2 != 0 {
				s.phase++
			}
			hz := math.Float32frombits(binary.LittleEndian.Uint32(m[16:]))
			if math.Abs(float64(hz)) <= 1e6 {
				s.doppler++
			}
		}
	}
	return nil
}

func (s *summary) sbf(f []byte) error {
	block := int(binary.LittleEndian.Uint16(f[4:]) & 0x1fff)
	frame, err := ingest.RestoreSBF(block, f[8:], f[:8])
	if err != nil {
		return err
	}
	if block == ingest.SBFMeasEpochBlock {
		s.epochs++
		if frame.HasSBFCodeMeasurement() {
			s.measured++
		}
	} else if _, ok := frame.SBFNavigation(); ok {
		s.verified++
		switch block {
		case 4093:
			s.navic++
		case 4270, 4271:
			s.l6++
			s.qzss++
		case 4066, 4067, 4068, 4228:
			s.qzss++
		}
	}
	return nil
}

func (s *summary) record(src io.Reader, dst io.Writer) error {
	r := bufio.NewReader(src)
	var buf [8192 + 8]byte
	for {
		if _, err := io.ReadFull(r, buf[:8]); err != nil {
			return err
		}
		var format string
		var n int
		switch string(buf[:2]) {
		case "\xb5\x62":
			format = "UBX"
			n = int(binary.LittleEndian.Uint16(buf[4:])) + 8
		case "$@":
			format = "SBF"
			n = int(binary.LittleEndian.Uint16(buf[6:]))
			if n < 8 || n > 8192 || n%4 != 0 {
				return fmt.Errorf("invalid SBF length %d", n)
			}
		default:
			return errors.New("expected UBX or SBF sync")
		}
		if n > len(buf) {
			return fmt.Errorf("oversized UBX frame (%d bytes)", n)
		}
		if s.format != "" && s.format != format {
			return errors.New("stream format changed")
		}
		if _, err := io.ReadFull(r, buf[8:n]); err != nil {
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		next := *s
		next.format = format
		var err error
		if format == "UBX" {
			err = next.ubx(buf[:n])
		} else {
			err = next.sbf(buf[:n])
		}
		if err != nil {
			return err
		}
		written, err := dst.Write(buf[:n])
		if err != nil {
			return fmt.Errorf("output: %w", err)
		}
		if written != n {
			return io.ErrShortWrite
		}
		next.frames++
		next.bytes += uint64(n)
		*s = next
	}
}

type options struct {
	addr, in, out string
	duration      time.Duration
}

func (o options) run(ctx context.Context, s *summary) error {
	if (o.addr == "") == (o.in == "") || o.duration < 0 || (o.duration != 0 && o.addr == "") {
		return errors.New("choose one of -addr host:port or -in file, with an optional positive -duration for TCP")
	}
	var src io.ReadCloser
	if o.addr != "" {
		d := net.Dialer{Timeout: 10 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", o.addr)
		if err != nil {
			return err
		}
		src = conn
		if o.duration > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, o.duration)
			defer cancel()
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
	} else if o.in == "-" {
		src = os.Stdin
	} else {
		file, err := os.Open(o.in)
		if err != nil {
			return err
		}
		src = file
	}
	defer src.Close()
	var dst io.Writer = io.Discard
	var file *os.File
	if o.out != "" {
		var err error
		file, err = os.OpenFile(o.out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		dst = file
	}
	err := s.record(src, dst)
	if file != nil {
		if closeErr := file.Close(); closeErr != nil {
			return closeErr
		}
	}
	if (o.addr == "" && err == io.EOF) || (ctx.Err() != nil && errors.Is(err, net.ErrClosed)) {
		if s.frames == 0 {
			return errors.New("no complete receiver frames")
		}
		return nil
	}
	if err == io.EOF {
		return errors.New("station disconnected")
	}
	return err
}

func main() {
	var o options
	flag.StringVar(&o.addr, "addr", "", "read-only TCP station host:port")
	flag.StringVar(&o.in, "in", "", "check a recorded stream (use - for stdin)")
	flag.StringVar(&o.out, "out", "", "create a native recording (default: summary only)")
	flag.DurationVar(&o.duration, "duration", 0, "TCP capture duration, e.g. 5m (default: until interrupted)")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx := context.Background()
	if o.addr != "" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
	}
	var s summary
	err := o.run(ctx, &s)
	if s.frames > 0 {
		fmt.Println(s)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "navcapture at byte %d: %v\n", s.bytes, err)
		os.Exit(1)
	}
}
