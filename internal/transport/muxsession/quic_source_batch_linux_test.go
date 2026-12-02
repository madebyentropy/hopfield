package muxsession

import (
	"bytes"
	"net"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestQUICPhysicalBatchPreservesDatagramsAndMetadata(t *testing.T) {
	for _, network := range []string{"udp4", "udp"} {
		t.Run(network, func(t *testing.T) {
			receiver, err := net.ListenUDP(network, &net.UDPAddr{})
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			if err := ipv4.NewPacketConn(receiver).SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true); err != nil {
				t.Fatal(err)
			}
			source := &sourceQUICListener{packet: receiver, oob: receiver}
			batch := source.physicalBatchReader()
			if batch == nil {
				t.Fatal("physical Linux UDP socket did not enable batching")
			}
			wrapped := &relabeledQUICOOBSocket{&relabeledQUICSocket{PacketConn: receiver}}
			if (&sourceQUICListener{packet: wrapped, oob: wrapped}).physicalBatchReader() != nil {
				t.Fatal("batch reader bypassed source-transforming wrapper")
			}
			if (&sourceQUICListener{packet: receiver}).physicalBatchReader() != nil {
				t.Fatal("basic packet mode enabled raw batch reads")
			}
			sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer sender.Close()
			const packets = 8
			messages := make([]ipv4.Message, packets)
			payloads := make([][]byte, packets)
			for i := range messages {
				// include a large legal UDP datagram to catch MTU-sized truncation.
				size := 100 + i
				if i == packets-1 {
					size = 60000
				}
				payloads[i] = bytes.Repeat([]byte{byte(i + 1)}, size)
				destination := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: receiver.LocalAddr().(*net.UDPAddr).Port}
				if _, err := sender.WriteToUDP(payloads[i], destination); err != nil {
					t.Fatal(err)
				}
				messages[i].Buffers = [][]byte{make([]byte, sourceQUICPacketBytes)}
				messages[i].OOB = make([]byte, sourceQUICOOBBytes)
			}
			if err := receiver.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			n, err := batch.ReadBatch(messages, 0)
			if err != nil || n != packets {
				t.Fatalf("queued datagrams did not batch: n=%d err=%v", n, err)
			}
			for i, message := range messages {
				if !bytes.Equal(message.Buffers[0][:message.N], payloads[i]) {
					t.Fatalf("datagram %d changed or was truncated", i)
				}
				if message.Addr.String() != sender.LocalAddr().String() {
					t.Fatalf("datagram %d lost its source: %v", i, message.Addr)
				}
				var metadata ipv4.ControlMessage
				if err := metadata.Parse(message.OOB[:message.NN]); err != nil || !metadata.Dst.Equal(net.IPv4(127, 0, 0, 1)) || metadata.IfIndex == 0 {
					t.Fatalf("datagram %d lost destination/interface metadata: %+v %v", i, metadata, err)
				}
			}
		})
	}
}
