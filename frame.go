package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ESPHome native API plaintext frame:
//
//	0x00 | varint payload length | varint message type | payload
//
// A preamble of 0x01 would announce the Noise-encrypted variant, which this
// satellite does not implement.

const maxFrameSize = 1 << 20

var errEncryptedClient = errors.New("client uses API encryption (Noise), which is not supported")

func writeFrame(w io.Writer, msgType int, payload []byte) error {
	buf := make([]byte, 0, len(payload)+8)
	buf = append(buf, 0)
	buf = binary.AppendUvarint(buf, uint64(len(payload)))
	buf = binary.AppendUvarint(buf, uint64(msgType))
	buf = append(buf, payload...)
	if _, err := w.Write(buf); err != nil {
		return fmt.Errorf("write frame type %d: %w", msgType, err)
	}
	return nil
}

func readFrame(r *bufio.Reader) (msgType int, payload []byte, err error) {
	preamble, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	switch preamble {
	case 0:
	case 1:
		return 0, nil, errEncryptedClient
	default:
		return 0, nil, fmt.Errorf("unexpected frame preamble 0x%02x", preamble)
	}
	size, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, nil, fmt.Errorf("read frame size: %w", err)
	}
	if size > maxFrameSize {
		return 0, nil, fmt.Errorf("frame of %d bytes exceeds limit %d", size, maxFrameSize)
	}
	typ, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, nil, fmt.Errorf("read frame type: %w", err)
	}
	payload = make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, fmt.Errorf("read frame payload: %w", err)
	}
	return int(typ), payload, nil
}
