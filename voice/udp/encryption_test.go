package udp

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"testing"

	"golang.org/x/crypto/nacl/secretbox"
)

var testSecret = [32]byte{
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
}

// testHeader builds a 12-byte RTP header like the one Connection writes.
func testHeader(seq uint16, ts uint32, ssrc uint32) []byte {
	h := make([]byte, packetHeaderSize)
	h[0] = 0x80 // version 2, no extension
	h[1] = 0x78 // payload type
	binary.BigEndian.PutUint16(h[2:4], seq)
	binary.BigEndian.PutUint32(h[4:8], ts)
	binary.BigEndian.PutUint32(h[8:12], ssrc)
	return h
}

func TestEncrypterRoundTrip(t *testing.T) {
	modes := []string{
		EncryptionAEADAES256GCMRTPSize,
		EncryptionAEADXChaCha20Poly1305RTPSize,
		EncryptionXSalsa20Poly1305,
	}

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			enc, err := newEncrypter(mode, testSecret)
			if err != nil {
				t.Fatal("failed to create encrypter:", err)
			}

			header := testHeader(1, 960, 1)
			opus := []byte("the quick brown fox jumps over the lazy dog")

			packet := enc.Seal(header, opus)
			got, err := enc.Open(packet)
			if err != nil {
				t.Fatal("failed to decrypt own packet:", err)
			}
			if !bytes.Equal(got, opus) {
				t.Fatalf("round trip mismatch: got %q, want %q", got, opus)
			}
		})
	}
}

func TestAEADCounterIncrements(t *testing.T) {
	enc, err := newEncrypter(EncryptionAEADAES256GCMRTPSize, testSecret)
	if err != nil {
		t.Fatal(err)
	}

	header := testHeader(1, 960, 1)
	p1 := enc.Seal(header, []byte("one"))
	p2 := enc.Seal(header, []byte("one"))

	// Same plaintext and AAD, so the ciphertexts may only differ through the
	// nonce counter. If they don't, the counter is broken and the stream is
	// catastrophically reusing nonces.
	if bytes.Equal(p1, p2) {
		t.Fatal("nonce counter did not increment between packets")
	}

	// The trailer carries the 32-bit counter in little-endian.
	if got := binary.LittleEndian.Uint32(p1[len(p1)-4:]); got != 0 {
		t.Fatalf("first packet counter = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint32(p2[len(p2)-4:]); got != 1 {
		t.Fatalf("second packet counter = %d, want 1", got)
	}
}

func TestXSalsaHasNoNonceTrailer(t *testing.T) {
	enc, err := newEncrypter(EncryptionXSalsa20Poly1305, testSecret)
	if err != nil {
		t.Fatal(err)
	}

	header := testHeader(1, 960, 1)
	packet := enc.Seal(header, []byte("opus"))

	want := packetHeaderSize + len("opus") + secretbox.Overhead
	if len(packet) != want {
		t.Fatalf("packet length = %d, want %d", len(packet), want)
	}
}

// TestAEADOpenDiscordStylePacket proves the receiver speaks the same wire
// format as an independent implementation: the packet is hand-built the way
// Discord's voice server builds AEAD rtpsize packets, including an RTP header
// extension.
func TestAEADOpenDiscordStylePacket(t *testing.T) {
	block, err := aes.NewCipher(testSecret[:])
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}

	// RTP header with the extension bit set and a one-word extension preamble
	// in the clear.
	header := make([]byte, packetHeaderSize+4)
	header[0] = 0x90 // version 2, extension bit
	header[1] = 0x78
	binary.BigEndian.PutUint16(header[2:4], 7)
	binary.BigEndian.PutUint32(header[4:8], 42)
	binary.BigEndian.PutUint32(header[8:12], 99)
	header[packetHeaderSize] = 0xbe
	header[packetHeaderSize+1] = 0xde
	binary.BigEndian.PutUint16(header[packetHeaderSize+2:], 1) // one 4-byte word

	// Discord encrypts the extension payload together with the Opus frame.
	extPayload := []byte{0x11, 0x22, 0x33, 0x44}
	opus := []byte("real opus frame")
	plaintext := append(append([]byte{}, extPayload...), opus...)

	var nonce [12]byte
	binary.LittleEndian.PutUint32(nonce[:], 5)

	packet := aead.Seal(nil, nonce[:], plaintext, header)
	packet = append(append([]byte{}, header...), packet...)
	packet = append(packet, nonce[:4]...)

	enc, err := newEncrypter(EncryptionAEADAES256GCMRTPSize, testSecret)
	if err != nil {
		t.Fatal(err)
	}

	got, err := enc.Open(packet)
	if err != nil {
		t.Fatal("failed to decrypt Discord-style packet:", err)
	}
	if !bytes.Equal(got, opus) {
		t.Fatalf("opus mismatch: got %q, want %q", got, opus)
	}
}

func TestAEADOpenTamperedPacket(t *testing.T) {
	enc, err := newEncrypter(EncryptionAEADAES256GCMRTPSize, testSecret)
	if err != nil {
		t.Fatal(err)
	}

	header := testHeader(1, 960, 1)
	packet := enc.Seal(header, []byte("some opus frame"))

	// Flip a bit inside the ciphertext; authentication must catch it.
	packet[len(packet)-6] ^= 0xff
	if _, err := enc.Open(packet); err == nil {
		t.Fatal("tampered packet decrypted successfully")
	}
}

func TestAEADOpenShortPacket(t *testing.T) {
	enc, err := newEncrypter(EncryptionAEADAES256GCMRTPSize, testSecret)
	if err != nil {
		t.Fatal(err)
	}

	for _, size := range []int{0, 4, packetHeaderSize - 1, packetHeaderSize, packetHeaderSize + 3} {
		if _, err := enc.Open(make([]byte, size)); err == nil {
			t.Fatalf("short packet of %d bytes decrypted successfully", size)
		}
	}
}

func TestUnknownModeRejected(t *testing.T) {
	if _, err := newEncrypter("not-a-real-mode", testSecret); err == nil {
		t.Fatal("unknown mode accepted")
	}
}
