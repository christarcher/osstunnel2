package tunnel

import (
	"encoding/binary"
	"errors"
)

const (
	frameOpen byte = iota + 1
	frameReady
	frameError
	frameData
	frameFIN
	frameReset
	framePing
	frameHeader = 9
	maxFrame    = 32 << 10
)

type frame struct {
	kind byte
	id   uint32
	data []byte
}

func appendFrame(dst []byte, f frame) []byte {
	dst = append(dst, f.kind)
	dst = binary.BigEndian.AppendUint32(dst, f.id)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(f.data)))
	return append(dst, f.data...)
}

func decodeBatch(data []byte, apply func(frame) error) error {
	if len(data) < 4 || string(data[:4]) != "OST1" {
		return errors.New("invalid batch header")
	}
	for data = data[4:]; len(data) > 0; {
		if len(data) < frameHeader {
			return errors.New("truncated frame header")
		}
		f := frame{kind: data[0], id: binary.BigEndian.Uint32(data[1:5])}
		n := int(binary.BigEndian.Uint32(data[5:9]))
		if n > maxFrame || n > len(data)-frameHeader || f.kind < frameOpen || f.kind > framePing {
			return errors.New("invalid frame")
		}
		f.data = data[frameHeader : frameHeader+n]
		if f.kind == framePing {
			if f.id != 0 || n != 0 {
				return errors.New("invalid ping")
			}
		} else if f.id == 0 || (f.kind != frameOpen && f.kind != frameData && f.kind != frameError && n != 0) {
			return errors.New("invalid control frame")
		}
		if err := apply(f); err != nil {
			return err
		}
		data = data[frameHeader+n:]
	}
	return nil
}
