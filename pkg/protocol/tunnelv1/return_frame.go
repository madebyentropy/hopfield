package tunnelv1

import (
	"encoding/binary"
	"errors"
	"io"
)

const MaxStreamDataBytes = 64 << 10

type ReturnFrameKind byte

const (
	ReturnAccepted ReturnFrameKind = 1
	ReturnRejected ReturnFrameKind = 2
	ReturnData     ReturnFrameKind = 4
	ReturnEnded    ReturnFrameKind = 5
)

var ErrReturnFrame = errors.New("visitor return frame is invalid")

// ReturnFrame is outer tunnel framing, never visitor TLS plaintext.
type ReturnFrame struct {
	Kind ReturnFrameKind
	Code ErrorCode
	Data []byte
}

func (f ReturnFrame) Validate() error {
	if f.Kind != ReturnRejected && f.Code != "" || f.Kind != ReturnData && len(f.Data) != 0 {
		return ErrReturnFrame
	}
	switch f.Kind {
	case ReturnAccepted, ReturnEnded:
	case ReturnRejected:
		if !validErrorCode(f.Code) {
			return ErrReturnFrame
		}
	case ReturnData:
		if len(f.Data) < 1 || len(f.Data) > MaxStreamDataBytes {
			return ErrReturnFrame
		}
	default:
		return ErrReturnFrame
	}
	return nil
}

func WriteReturnFrame(w io.Writer, f ReturnFrame) error {
	wire, err := encodeReturnFrame(nil, f)
	if err != nil {
		return err
	}
	return writeReturnFrame(w, wire)
}

// ReturnFrameEncoder reuses bounded wire storage across one stream's frames.
// its zero value is ready to use. callers must serialize writes, and the writer
// must not retain the supplied bytes after Write returns.
type ReturnFrameEncoder struct {
	wire []byte
}

func (e *ReturnFrameEncoder) Write(w io.Writer, f ReturnFrame) error {
	wire, err := encodeReturnFrame(e.wire, f)
	if err != nil {
		return err
	}
	e.wire = wire
	return writeReturnFrame(w, wire)
}

func encodeReturnFrame(wire []byte, f ReturnFrame) ([]byte, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	var payload []byte
	switch f.Kind {
	case ReturnRejected:
		payload = []byte(f.Code)
	case ReturnData:
		payload = f.Data
	}
	length := 5 + len(payload)
	if cap(wire) < length {
		wire = make([]byte, length)
	} else {
		wire = wire[:length]
	}
	wire[0] = byte(f.Kind)
	binary.BigEndian.PutUint32(wire[1:5], uint32(len(payload)))
	copy(wire[5:], payload)
	return wire, nil
}

func writeReturnFrame(w io.Writer, wire []byte) error {
	n, err := w.Write(wire)
	if err == nil && n != len(wire) {
		err = io.ErrShortWrite
	}
	return err
}

func ReadReturnFrame(r io.Reader) (ReturnFrame, error) {
	var header [5]byte
	var payload []byte
	return readReturnFrame(r, header[:], &payload)
}

// ReturnFrameDecoder reuses bounded header and payload storage for one stream.
// its zero value is ready to use. Read must not run concurrently; returned Data
// remains valid only until the next Read. unlike this decoder, ReadReturnFrame
// returns independently owned Data.
type ReturnFrameDecoder struct {
	header  [5]byte
	payload []byte
}

func (d *ReturnFrameDecoder) Read(r io.Reader) (ReturnFrame, error) {
	return readReturnFrame(r, d.header[:], &d.payload)
}

func readReturnFrame(r io.Reader, header []byte, storage *[]byte) (ReturnFrame, error) {
	if _, err := io.ReadFull(r, header); err != nil {
		return ReturnFrame{}, err
	}
	f := ReturnFrame{Kind: ReturnFrameKind(header[0])}
	length := binary.BigEndian.Uint32(header[1:])
	switch f.Kind {
	case ReturnAccepted, ReturnEnded:
		if length != 0 {
			return f, ErrReturnFrame
		}
	case ReturnRejected:
		if length < 1 || length > 128 {
			return f, ErrReturnFrame
		}
	case ReturnData:
		if length < 1 || length > MaxStreamDataBytes {
			return f, ErrReturnFrame
		}
	default:
		return f, ErrReturnFrame
	}
	payload := *storage
	if cap(payload) < int(length) {
		payload = make([]byte, length)
	} else {
		payload = payload[:length]
	}
	*storage = payload
	if _, err := io.ReadFull(r, payload); err != nil {
		return f, err
	}
	switch f.Kind {
	case ReturnRejected:
		f.Code = ErrorCode(payload)
	case ReturnData:
		f.Data = payload
	}
	return f, f.Validate()
}
