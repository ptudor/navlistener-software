package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "ingest", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func syntheticUBX(id byte, body []byte) []byte {
	b := append([]byte{0xb5, 0x62, 2, id, byte(len(body)), byte(len(body) >> 8)}, body...)
	var a, c byte
	for _, x := range b[2:] {
		a += x
		c += a
	}
	return append(b, a, c)
}

func rawx() []byte {
	b := make([]byte, 16+32*255)
	b[11], b[13] = 255, 1
	b[16+30] = 3
	b[16+32+30] = 1
	binary.LittleEndian.PutUint32(b[16+16:], 0x7fc00000)
	return syntheticUBX(0x15, b)
}

func TestNative(t *testing.T) {
	// The first 41 SFRBX frames end before the first NMEA sentence.
	ubx := fixture(t, "f9p_capture.ubx")[:1600]
	sbf := fixture(t, "mosaic_g5_navigation.sbf")
	for _, test := range []struct {
		data []byte
		want summary
	}{
		{ubx, summary{format: "UBX", frames: 41, bytes: 1600, navigation: 41}},
		{sbf, summary{format: "SBF", frames: 1744, bytes: 96664, verified: 966}},
		{rawx(), summary{format: "UBX", frames: 1, bytes: 8184, epochs: 1, code: 2, phase: 1, doppler: 254}},
	} {
		var s summary
		var out bytes.Buffer
		err := s.record(iotest.OneByteReader(bytes.NewReader(test.data)), &out)
		if err != io.EOF || !bytes.Equal(out.Bytes(), test.data) || s != test.want {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func TestStopBeforeInvalidFrame(t *testing.T) {
	good := rawx()
	bad := rawx()
	bad[100] ^= 4
	sbf := fixture(t, "mosaic_g5_navigation.sbf")
	corrupt := bytes.Clone(sbf)
	corrupt[8] ^= 1
	for _, data := range [][]byte{bad, good[:1], good[:8], good[:len(good)-1], make([]byte, 10), sbf,
		syntheticUBX(0x15, []byte{0}), syntheticUBX(0x13, []byte{0}), {0xb5, 0x62, 2, 0x15, 255, 255, 0, 0}} {
		var s summary
		var out bytes.Buffer
		err := s.record(io.MultiReader(bytes.NewReader(good), bytes.NewReader(data)), &out)
		if err == nil || err == io.EOF || s.frames != 1 || !bytes.Equal(out.Bytes(), good) {
			t.Errorf("accepted a broken capture: %s, %v", s, err)
		}
	}
	for _, data := range [][]byte{corrupt, {'$', '@', 0, 0, 0, 0, 6, 0}} {
		var s summary
		if err := s.record(bytes.NewReader(data), io.Discard); err == nil || err == io.EOF || s.frames != 0 {
			t.Errorf("invalid SBF: %s, %v", s, err)
		}
	}
}

func TestReadOnlyTCP(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := t.TempDir()
	name := filepath.Join(dir, "session.ubx")
	data := rawx()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, err = conn.Write(append(bytes.Clone(data), data[:101]...))
		if err != nil {
			done <- err
			return
		}
		var b [1]byte
		if _, err = conn.Read(b[:]); err != io.EOF {
			done <- errors.New("recorder wrote to station or failed to close")
			return
		}
		done <- nil
	}()
	var s summary
	o := options{addr: listener.Addr().String(), out: name, duration: 300 * time.Millisecond}
	if err := o.run(ctx, &s); err != nil || s.frames != 1 {
		t.Fatalf("%s: %v", s, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(file, data) {
		t.Fatal("partial frame in recording", err)
	}
	o = options{in: name, out: name}
	if err := o.run(ctx, &summary{}); !errors.Is(err, os.ErrExist) {
		t.Fatal("overwrite allowed", err)
	}
	o.out = ""
	var replay summary
	if err := o.run(ctx, &replay); err != nil || replay != s {
		t.Fatalf("replay %s: %v", replay, err)
	}
}
