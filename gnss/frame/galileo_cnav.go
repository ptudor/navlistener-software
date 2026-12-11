package frame

import (
	"encoding/binary"
	"errors"
)

// Galileo E6-B C/NAV decoding (GAL-HAS-SIS-ICD 1.0 §2.3–§3). A u-blox receiver
// delivers each one-second C/NAV page as one 16-word SFRBX (sigId 8), packed
// MSB-first across the full 32-bit words: 14 reserved bits, the 448-bit HAS page
// (a 24-bit header and a 424-bit encoded page), a 24-bit CRC and six tail bits,
// then 20 bits of word padding. The ICD prints its own sample page in the same
// sixteen words (Annex C), which is the layout test here, and the decoder was
// checked against pages captured from a ZED-X20P.
//
// A page is one row of a Reed-Solomon coded message, not a message: the HAS
// content is recovered from several pages by RecoverHASMessage and read by
// ParseHASMessage (galileo_has.go).

const (
	galileoCNAVWords = 16
	// The CRC protects the reserved field and the HAS page (462 bits, §2.3.3) and
	// follows them, so the check runs over bits 0..485.
	galileoCNAVProtectedBits = 14 + 448 + 24
	galileoCNAVHeaderBit     = 14
	galileoCNAVEncodedBit    = galileoCNAVHeaderBit + 24

	// hasDummyHeader is the whole 24-bit header of a page sent when a satellite
	// has no HAS data to relay (§2.4.1). Its fields mean nothing.
	hasDummyHeader = 0xAF3BC3

	// HASPageOctets is the length of one HAS encoded page (424 bits).
	HASPageOctets = 53
	// HASMaxPages is the largest message, in pages before encoding (K, §6.2).
	HASMaxPages = 32
	// HASMaxPageID is the highest encoded page ID (N, §6.2).
	HASMaxPageID = 255
)

// ErrHASReserved is returned for a CRC-valid page whose header carries a
// value the ICD reserves where a decoder needs a defined one.
var ErrHASReserved = errors.New("frame: Galileo HAS page header uses a reserved value")

// HASStatus is the two-bit HAS Status field of a page header (Table 9).
type HASStatus uint8

const (
	HASStatusTest        HASStatus = 0 // testing; nominal performance may not be met
	HASStatusOperational HASStatus = 1
	HASStatusReserved    HASStatus = 2
	HASStatusDoNotUse    HASStatus = 3 // stop using HAS and discard earlier messages
)

// String returns the feed name of the status.
func (s HASStatus) String() string {
	switch s {
	case HASStatusTest:
		return "test"
	case HASStatusOperational:
		return "operational"
	case HASStatusDoNotUse:
		return "do_not_use"
	default:
		return "reserved"
	}
}

// GalileoCNAV is one CRC-valid E6-B C/NAV page.
type GalileoCNAV struct {
	// Dummy marks a page with no HAS data. Every other field is then zero.
	Dummy       bool
	Status      HASStatus
	MessageType int // 1 is the satellite corrections message; 0, 2 and 3 are reserved
	MessageID   int // 0..31
	MessageSize int // pages in the message before encoding, 1..32
	PageID      int // 1..255, the row of the encoded message this page carries
	Encoded     [HASPageOctets]byte
}

// DecodeGalileoCNAV decodes one C/NAV page (sixteen words). It returns ErrBadCRC
// for a page that fails its checksum and ErrHASReserved for a data page with
// the reserved page ID 0.
func DecodeGalileoCNAV(words []uint32) (*GalileoCNAV, error) {
	if len(words) < galileoCNAVWords {
		return nil, ErrShortFrame
	}
	buf := make([]byte, galileoCNAVWords*4)
	for i := 0; i < galileoCNAVWords; i++ {
		binary.BigEndian.PutUint32(buf[i*4:], words[i])
	}
	if !CheckCRC24QBits(buf, 0, galileoCNAVProtectedBits) {
		return nil, ErrBadCRC
	}
	r := NewBitReaderN(buf, galileoCNAVProtectedBits)
	header, _ := r.Bits(galileoCNAVHeaderBit, 24)
	if header == hasDummyHeader {
		return &GalileoCNAV{Dummy: true}, nil
	}
	page := &GalileoCNAV{
		Status:      HASStatus(header >> 22),
		MessageType: int(header >> 18 & 3),
		MessageID:   int(header >> 13 & 31),
		MessageSize: int(header>>8&31) + 1,
		PageID:      int(header & 255),
	}
	if page.PageID == 0 {
		return nil, ErrHASReserved
	}
	for i := range page.Encoded {
		octet, _ := r.Bits(galileoCNAVEncodedBit+8*i, 8)
		page.Encoded[i] = byte(octet)
	}
	return page, nil
}

// EncodeGalileoCNAV builds the sixteen words of a C/NAV page with a valid
// checksum, the inverse of DecodeGalileoCNAV. The reserved field is sent as
// ones, as the satellites send it on data pages. It serves tests and replay
// tools; it reports false for a field outside its range.
func EncodeGalileoCNAV(page GalileoCNAV) ([]uint32, bool) {
	header := uint32(hasDummyHeader)
	if !page.Dummy {
		if page.Status > 3 || page.MessageType < 0 || page.MessageType > 3 || page.MessageID < 0 || page.MessageID > 31 ||
			page.MessageSize < 1 || page.MessageSize > HASMaxPages || page.PageID < 1 || page.PageID > HASMaxPageID {
			return nil, false
		}
		header = uint32(page.Status)<<22 | uint32(page.MessageType)<<18 | uint32(page.MessageID)<<13 |
			uint32(page.MessageSize-1)<<8 | uint32(page.PageID)
	}
	buf := make([]byte, galileoCNAVWords*4)
	put := func(start, n int, value uint32) {
		for i := 0; i < n; i++ {
			if value>>uint(n-1-i)&1 != 0 {
				buf[(start+i)>>3] |= 1 << uint(7-(start+i)&7)
			}
		}
	}
	put(0, galileoCNAVHeaderBit, 0x3FFF)
	put(galileoCNAVHeaderBit, 24, header)
	for i, octet := range page.Encoded {
		put(galileoCNAVEncodedBit+8*i, 8, uint32(octet))
	}
	put(galileoCNAVProtectedBits-24, 24, CRC24QBits(buf, 0, galileoCNAVProtectedBits-24))
	words := make([]uint32, galileoCNAVWords)
	for i := range words {
		words[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return words, true
}
