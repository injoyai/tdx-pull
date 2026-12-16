package acceptance_test

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"testing"

	"github.com/injoyai/ios/v2"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type singlePool[T tdx.CommonClient] struct{ c T }

func (p singlePool[T]) DoContext(ctx context.Context, f func(T) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(tdx.WithContext(ctx, p.c))
}

// 两种协议均只在第一页返回一根 2026-11-20 09:32 的分钟线。
func minuteDial(t *testing.T) ios.DialFunc {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan struct{})
	t.Cleanup(func() {
		client.Close()
		server.Close()
		<-done
	})
	go func() {
		defer close(done)
		for {
			var h [12]byte
			if _, err := io.ReadFull(server, h[:]); err != nil {
				return
			}
			n := int(binary.LittleEndian.Uint16(h[6:8])) - 2
			if n < 0 {
				return
			}
			b := make([]byte, n)
			if _, err := io.ReadFull(server, b); err != nil {
				return
			}
			if binary.LittleEndian.Uint32(h[1:5]) == 0 {
				continue
			}
			data := minutePage(binary.LittleEndian.Uint16(h[10:12]), b)
			if err := writeFrame(server, h[:], data); err != nil {
				return
			}
		}
	}()
	return func(context.Context) (ios.ReadWriteCloser, string, error) { return client, "offline", nil }
}

func writeFrame(w net.Conn, h, data []byte) error {
	resp := make([]byte, 16+len(data))
	copy(resp, []byte{0xb1, 0xcb, 0x74, 0, 0x1c})
	copy(resp[5:9], h[1:5])
	copy(resp[10:12], h[10:12])
	binary.LittleEndian.PutUint16(resp[12:14], uint16(len(data)))
	binary.LittleEndian.PutUint16(resp[14:16], uint16(len(data)))
	copy(resp[16:], data)
	_, err := w.Write(resp)
	return err
}

func minutePage(kind uint16, b []byte) []byte {
	const date = uint16((2026-2004)<<11 | 11*100 + 20)
	const minute = uint16(9*60 + 32)
	switch kind {
	case protocol.TypeKline:
		if len(b) < 16 || binary.LittleEndian.Uint16(b[12:14]) != 0 {
			return protocol.Bytes(uint16(0))
		}
		data := protocol.Bytes(uint16(1))
		data = binary.LittleEndian.AppendUint16(data, date)
		data = binary.LittleEndian.AppendUint16(data, minute)
		// 开盘价 10000 的标准变长编码，其他三个价格差均为 0。
		data = append(data, 0x90, 0x9c, 0x01, 0, 0, 0)
		data = binary.LittleEndian.AppendUint32(data, math.Float32bits(100))
		return binary.LittleEndian.AppendUint32(data, math.Float32bits(1000))
	case protocol.TypeExBars:
		if len(b) < 18 || binary.LittleEndian.Uint32(b[14:18]) != 0 {
			return make([]byte, 20)
		}
		data := binary.LittleEndian.AppendUint16(make([]byte, 18), 1)
		data = binary.LittleEndian.AppendUint16(data, date)
		data = binary.LittleEndian.AppendUint16(data, minute)
		for range 4 {
			data = binary.LittleEndian.AppendUint32(data, math.Float32bits(10))
		}
		data = binary.LittleEndian.AppendUint32(data, math.Float32bits(0.001))
		data = binary.LittleEndian.AppendUint32(data, 2)
		return binary.LittleEndian.AppendUint32(data, math.Float32bits(10))
	}
	return nil
}
