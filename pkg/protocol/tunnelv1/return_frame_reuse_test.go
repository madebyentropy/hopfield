package tunnelv1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"testing"
)

func TestReturnFrameCodecsPreserveWireAndBoundedStorage(t *testing.T) {
	var encoder ReturnFrameEncoder
	var decoder ReturnFrameDecoder
	var wire bytes.Buffer
	for _, size := range []int{1, 256, MaxStreamDataBytes, 5, 16 << 10} {
		for _, frame := range []ReturnFrame{
			{Kind: ReturnAccepted},
			{Kind: ReturnData, Data: bytes.Repeat([]byte{0x80}, size)},
			{Kind: ReturnRejected, Code: CapacityExceeded},
			{Kind: ReturnEnded},
		} {
			wire.Reset()
			if err := encoder.Write(&wire, frame); err != nil {
				t.Fatal(err)
			}
			var reference bytes.Buffer
			if err := WriteReturnFrame(&reference, frame); err != nil || !bytes.Equal(wire.Bytes(), reference.Bytes()) {
				t.Fatal("encoder changed wire", err)
			}
			got, err := decoder.Read(&wire)
			if err != nil || !reflect.DeepEqual(got, frame) || wire.Len() != 0 {
				t.Fatal("decoder changed frame or consumption", got, err, wire.Len())
			}
			if cap(encoder.wire) > MaxStreamDataBytes+5 || cap(decoder.payload) > MaxStreamDataBytes {
				t.Fatal("codec exceeded protocol storage bound", cap(encoder.wire), cap(decoder.payload))
			}
		}
	}
}

func TestReturnFrameCodecsReuseWithoutPerFrameAllocation(t *testing.T) {
	frame := ReturnFrame{Kind: ReturnData, Data: bytes.Repeat([]byte{0x80}, 16<<10)}
	var wire bytes.Buffer
	if err := WriteReturnFrame(&wire, frame); err != nil {
		t.Fatal(err)
	}
	reader := bytes.NewReader(wire.Bytes())
	var encoder ReturnFrameEncoder
	var decoder ReturnFrameDecoder
	if err := encoder.Write(io.Discard, frame); err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Read(reader); err != nil {
		t.Fatal(err)
	}
	allocations := testing.AllocsPerRun(20, func() {
		reader.Reset(wire.Bytes())
		got, err := decoder.Read(reader)
		if err != nil || !bytes.Equal(got.Data, frame.Data) {
			t.Fatal("reused decoder changed data", err)
		}
		if err := encoder.Write(io.Discard, frame); err != nil {
			t.Fatal(err)
		}
	})
	if allocations != 0 {
		t.Fatal("warm codecs allocated per frame", allocations)
	}
}

func TestReturnFrameCodecsRejectInvalidInputBeforePayload(t *testing.T) {
	var encoder ReturnFrameEncoder
	if err := encoder.Write(io.Discard, ReturnFrame{Kind: ReturnData, Data: []byte("warm")}); err != nil {
		t.Fatal(err)
	}
	for _, frame := range []ReturnFrame{
		{Kind: ReturnData}, {Kind: ReturnData, Data: make([]byte, MaxStreamDataBytes+1)},
		{Kind: ReturnAccepted, Data: []byte("forbidden")}, {Kind: ReturnRejected, Code: "unknown"},
	} {
		var out bytes.Buffer
		if err := encoder.Write(&out, frame); !errors.Is(err, ErrReturnFrame) || out.Len() != 0 {
			t.Fatal("invalid frame wrote bytes", err)
		}
	}
	var decoder ReturnFrameDecoder
	for _, test := range []struct {
		kind ReturnFrameKind
		size uint32
	}{
		{ReturnAccepted, 1}, {ReturnEnded, 1}, {ReturnRejected, 0}, {ReturnRejected, 129},
		{ReturnData, 0}, {ReturnData, MaxStreamDataBytes + 1}, {99, 1},
	} {
		header := binary.BigEndian.AppendUint32([]byte{byte(test.kind)}, test.size)
		r := &headerOnlyReader{header: bytes.NewReader(header)}
		if _, err := decoder.Read(r); !errors.Is(err, ErrReturnFrame) || r.payloadReads != 0 {
			t.Fatal("invalid length read payload", err)
		}
	}
}

func TestReturnFrameCodecsPreserveTruncationAndWriteFailures(t *testing.T) {
	var encoder ReturnFrameEncoder
	var decoder ReturnFrameDecoder
	var wire bytes.Buffer
	frame := ReturnFrame{Kind: ReturnData, Data: []byte("TLS")}
	if err := encoder.Write(&wire, frame); err != nil {
		t.Fatal(err)
	}
	for cut := range wire.Len() {
		got, err := decoder.Read(bytes.NewReader(wire.Bytes()[:cut]))
		if err == nil || len(got.Data) != 0 {
			t.Fatal("decoder exposed an incomplete frame", cut, got, err)
		}
	}
	for _, short := range []bool{false, true} {
		cause := errors.New("write failed")
		w := &failingWriter{failAt: 1, short: short, failure: cause}
		want := cause
		if short {
			want = io.ErrShortWrite
		}
		if err := encoder.Write(w, frame); !errors.Is(err, want) {
			t.Fatal("encoder lost write failure", err)
		}
	}
}

func TestReadReturnFrameKeepsIndependentPayloadOwnership(t *testing.T) {
	var wire bytes.Buffer
	for _, data := range []string{"first", "later"} {
		if err := WriteReturnFrame(&wire, ReturnFrame{Kind: ReturnData, Data: []byte(data)}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := ReadReturnFrame(&wire)
	if err != nil {
		t.Fatal(err)
	}
	later, err := ReadReturnFrame(&wire)
	if err != nil || string(first.Data) != "first" || string(later.Data) != "later" {
		t.Fatal("stateless API reused caller-owned payload", first, later, err)
	}
}
