package udp

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/nacl/secretbox"
)

// Voice UDP encryption modes that this package understands, as named inside
// the Select Protocol command and the Session Description payload.
//
// https://discord.com/developers/docs/topics/voice-connections#transport-encryption-and-sending-voice
const (
	// EncryptionXSalsa20Poly1305 is the legacy voice encryption mode. Discord
	// has deprecated it, so it is only used if the voice server negotiates it.
	EncryptionXSalsa20Poly1305 = "xsalsa20_poly1305"

	// EncryptionAEADAES256GCMRTPSize is the preferred voice encryption mode.
	EncryptionAEADAES256GCMRTPSize = "aead_aes256_gcm_rtpsize"

	// EncryptionAEADXChaCha20Poly1305RTPSize is an AEAD alternative that some
	// voice servers may negotiate.
	EncryptionAEADXChaCha20Poly1305RTPSize = "aead_xchacha20_poly1305_rtpsize"
)

// PreferredEncryptionMode is the encryption mode that this library asks the
// voice server for during protocol selection.
const PreferredEncryptionMode = EncryptionAEADAES256GCMRTPSize

// encrypter seals and opens voice UDP packets for one negotiated encryption
// mode. Implementations keep the sending nonce counter and reusable decryption
// buffers internally, so they are not safe for concurrent use. This matches the
// Connection, which is not thread-safe either.
//
// The RTP packet layout that AEAD implementations produce and consume is:
//
//	+------------------+-------------------------+----------+
//	| RTP header (AAD) | encrypted payload + tag | nonce[:4]|
//	+------------------+-------------------------+----------+
//
// For xsalsa20_poly1305, the whole RTP header is instead used as the nonce and
// nothing is appended to the packet.
type encrypter interface {
	// Seal returns a freshly allocated full RTP packet carrying the given Opus
	// frame. The returned packet stays valid indefinitely.
	Seal(header []byte, opus []byte) []byte

	// Open decrypts a full RTP packet and returns the Opus frame. The returned
	// frame is only valid until the next Open call. It returns
	// ErrDecryptionFailed if the packet cannot be decrypted.
	Open(packet []byte) ([]byte, error)
}

// newEncrypter creates an encrypter for the negotiated mode.
func newEncrypter(mode string, secret [32]byte) (encrypter, error) {
	switch mode {
	case EncryptionAEADAES256GCMRTPSize:
		return newAEADEncrypter(secret, 12)
	case EncryptionAEADXChaCha20Poly1305RTPSize:
		return newAEADEncrypter(secret, 24)
	case EncryptionXSalsa20Poly1305:
		return newXSalsaEncrypter(secret), nil
	default:
		return nil, fmt.Errorf("unknown encryption mode %q", mode)
	}
}

// aeadEncrypter implements the AEAD RTP size modes. The nonce is the sending
// 32-bit counter in little-endian, zero-padded to the cipher's nonce size, and
// the sender appends the 4 counter bytes to the packet so the receiver can
// reconstruct the nonce without out-of-band state.
type aeadEncrypter struct {
	aead    cipher.AEAD
	nonce   []byte
	counter uint32
	recvBuf []byte
}

func newAEADEncrypter(secret [32]byte, nonceSize int) (*aeadEncrypter, error) {
	var aead cipher.AEAD
	var err error

	switch nonceSize {
	case 12:
		var block cipher.Block
		block, err = aes.NewCipher(secret[:])
		if err == nil {
			aead, err = cipher.NewGCM(block)
		}
	case 24:
		aead, err = chacha20poly1305.NewX(secret[:])
	default:
		return nil, fmt.Errorf("invalid nonce size %d", nonceSize)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create AEAD cipher: %w", err)
	}

	return &aeadEncrypter{
		aead:    aead,
		nonce:   make([]byte, nonceSize),
		recvBuf: make([]byte, 0, 1400),
	}, nil
}

func (e *aeadEncrypter) Seal(header []byte, opus []byte) []byte {
	// The counter is a 32-bit value per Discord's spec; wrapping is expected.
	binary.LittleEndian.PutUint32(e.nonce, e.counter)
	e.counter++

	var buf []byte
	buf = append(buf, header...)
	buf = e.aead.Seal(buf, e.nonce, opus, header)
	return append(buf, e.nonce[:4]...)
}

func (e *aeadEncrypter) Open(packet []byte) ([]byte, error) {
	if len(packet) < packetHeaderSize+4 {
		return nil, ErrDecryptionFailed
	}

	// RFC 3550: the RTP header is 12 bytes plus 4 bytes per CSRC. When the
	// extension bit is set, the 4-byte extension preamble is unencrypted and
	// belongs to the AAD, while the extension payload is encrypted along with
	// the Opus frame.
	aadLen := packetHeaderSize + int(packet[0]&0x0F)*4

	var extPayload int
	if packet[0]&0x10 != 0 {
		aadLen += 4
		if len(packet) < aadLen {
			return nil, ErrDecryptionFailed
		}
		extPayload = int(binary.BigEndian.Uint16(packet[aadLen-2:aadLen])) * 4
	}

	if len(packet) < aadLen+4 {
		return nil, ErrDecryptionFailed
	}

	// The trailing 4 bytes carry the sender's nonce counter; the rest of the
	// nonce is zero.
	clear(e.nonce)
	copy(e.nonce, packet[len(packet)-4:])

	plain, err := e.aead.Open(e.recvBuf[:0], e.nonce, packet[aadLen:len(packet)-4], packet[:aadLen])
	if err != nil {
		return nil, ErrDecryptionFailed
	}
	e.recvBuf = plain

	// Drop the decrypted extension payload, leaving only the Opus frame.
	if extPayload > 0 {
		if len(plain) < extPayload {
			return nil, ErrDecryptionFailed
		}
		plain = plain[extPayload:]
	}

	return plain, nil
}

// xsalsaEncrypter implements the legacy secretbox-based mode, where the first
// 12 bytes of the packet are used as the nonce and nothing is appended.
type xsalsaEncrypter struct {
	secret  [32]byte
	nonce   [24]byte
	recvBuf []byte
}

func newXSalsaEncrypter(secret [32]byte) *xsalsaEncrypter {
	return &xsalsaEncrypter{
		secret:  secret,
		recvBuf: make([]byte, 0, 1400),
	}
}

func (e *xsalsaEncrypter) Seal(header []byte, opus []byte) []byte {
	copy(e.nonce[:packetHeaderSize], header)

	var buf []byte
	buf = append(buf, header...)
	return secretbox.Seal(buf, opus, &e.nonce, &e.secret)
}

func (e *xsalsaEncrypter) Open(packet []byte) ([]byte, error) {
	if len(packet) < packetHeaderSize {
		return nil, ErrDecryptionFailed
	}

	copy(e.nonce[:packetHeaderSize], packet)

	plain, ok := secretbox.Open(e.recvBuf[:0], packet[packetHeaderSize:], &e.nonce, &e.secret)
	if !ok {
		return nil, ErrDecryptionFailed
	}
	e.recvBuf = plain

	// For this mode, RTP header extensions ride inside the encrypted payload:
	// drop the extension preamble and payload, leaving only the Opus frame.
	// Packets with the marker bit set are RTCP and keep their payload as-is.
	if packet[0]&0x10 != 0 && packet[1]&0x80 == 0 && len(plain) >= 4 {
		shift := 4 + 4*int(binary.BigEndian.Uint16(plain[2:4]))
		if len(plain) > shift {
			plain = plain[shift:]
		}
	}

	return plain, nil
}
