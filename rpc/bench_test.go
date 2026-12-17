package rpc_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"capnproto.org/go/capnp/v3"
	"capnproto.org/go/capnp/v3/flowcontrol"
	"capnproto.org/go/capnp/v3/rpc"
	testcp "capnproto.org/go/capnp/v3/rpc/internal/testcapnp"
	"capnproto.org/go/capnp/v3/rpc/transport"
)

type benchmarkStreamingConfig struct {
	FlowLimit    int64
	MessageCount int
	MessageSize  int
}

func BenchmarkStreaming(b *testing.B) {
	cfg := benchmarkStreamingConfig{
		MessageSize: 32,
	}
	for i := 0; i < 10; i++ {
		cfg.MessageSize *= 2
		cfg.MessageCount = 1 << 16
		cfg.FlowLimit = int64(cfg.MessageSize) * (1 << 12)
		b.Run(fmt.Sprintf("MessageSize=0x%x,MessageCount=0x%x,FlowLimit=0x%x",
			cfg.MessageSize, cfg.MessageCount, cfg.FlowLimit),
			func(b *testing.B) {
				benchmarkStreaming(b, &cfg)
			})
	}
}

func benchmarkStreaming(b *testing.B, cfg *benchmarkStreamingConfig) {
	ctx := context.Background()
	p1, p2 := net.Pipe()
	srv := testcp.StreamTest_ServerToClient(nullStream{})
	conn1 := rpc.NewConn(rpc.NewStreamTransport(p1), &rpc.Options{
		BootstrapClient: capnp.Client(srv),
	})
	defer conn1.Close()
	conn2 := rpc.NewConn(rpc.NewStreamTransport(p2), nil)
	defer conn2.Close()
	bootstrap := testcp.StreamTest(conn2.Bootstrap(ctx))
	defer bootstrap.Release()
	bootstrap.SetFlowLimiter(flowcontrol.NewFixedLimiter(cfg.FlowLimit))
	data := make([]byte, cfg.MessageSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < cfg.MessageCount; j++ {
			err := bootstrap.Push(ctx, func(p testcp.StreamTest_push_Params) error {
				return p.SetData(data)
			})
			if err != nil {
				b.Fatalf("Streaming call #%v failed: %v", j, err)
			}
		}
	}
	if err := bootstrap.WaitStreaming(); err != nil {
		b.Errorf("Error waiting on streaming calls: %v", err)
	}
}

// nullStream implements testcp.StreamTest, ignoring the data it is sent.
type nullStream struct {
}

func (nullStream) Push(context.Context, testcp.StreamTest_push) error {
	return nil
}

func BenchmarkPingPong(b *testing.B) {
	p1, p2 := net.Pipe()
	srv := testcp.PingPong_ServerToClient(pingPongServer{})
	conn1 := rpc.NewConn(rpc.NewStreamTransport(p2), &rpc.Options{
		Logger:          testErrorReporter{tb: b},
		BootstrapClient: capnp.Client(srv),
	})
	defer func() {
		<-conn1.Done()
		if err := conn1.Close(); err != nil {
			b.Error("conn1.Close:", err)
		}
	}()
	conn2 := rpc.NewConn(rpc.NewStreamTransport(p1), &rpc.Options{
		Logger: testErrorReporter{tb: b},
	})
	defer func() {
		if err := conn2.Close(); err != nil {
			b.Error("conn2.Close:", err)
		}
	}()

	ctx := context.Background()
	client := testcp.PingPong(conn2.Bootstrap(ctx))
	defer client.Release()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ans, release := client.EchoNum(ctx, func(args testcp.PingPong_echoNum_Params) error {
			args.SetN(42)
			return nil
		})
		result, err := ans.Struct()
		if err != nil {
			release()
			b.Errorf("call failed on iteration %d: %v", i, err)
			break
		}
		n := result.N()
		release()
		if n != 42 {
			b.Errorf("n = %d; want 42", n)
			break
		}
	}
}

type pingPongServer struct{}

func (pingPongServer) EchoNum(ctx context.Context, call testcp.PingPong_echoNum) error {
	out, err := call.AllocResults()
	if err != nil {
		return err
	}
	out.SetN(call.Args().N())
	return nil
}

func BenchmarkStreamingTCP(b *testing.B) {
	b.Run("Stream", func(b *testing.B) {
		benchmarkStreamingTCP(b, false)
	})
	b.Run("Grouped", func(b *testing.B) {
		benchmarkStreamingTCP(b, true)
	})
}

func benchmarkStreamingTCP(b *testing.B, grouped bool) {
	const (
		batchSize   = 256
		payloadSize = 128
		flowLimit   = 64 * 1024
	)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	srvConnCh := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			srvConnCh <- c
		}
	}()

	cliRaw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	srvRaw := <-srvConnCh

	var writes, wireBytes atomic.Int64
	srvRW := &countingConn{Conn: srvRaw, writes: &writes, bytes: &wireBytes}
	cliRW := &countingConn{Conn: cliRaw, writes: &writes, bytes: &wireBytes}

	newTr := func(rwc io.ReadWriteCloser) rpc.Transport {
		if grouped {
			return newBenchGroupedTransport(rwc)
		}
		return rpc.NewStreamTransport(rwc)
	}

	ctx := context.Background()
	srv := testcp.StreamTest_ServerToClient(nullStream{})
	conn1 := rpc.NewConn(newTr(srvRW), &rpc.Options{
		BootstrapClient: capnp.Client(srv),
	})
	defer conn1.Close()

	conn2 := rpc.NewConn(newTr(cliRW), nil)
	defer conn2.Close()

	bootstrap := testcp.StreamTest(conn2.Bootstrap(ctx))
	defer bootstrap.Release()
	bootstrap.SetFlowLimiter(flowcontrol.NewFixedLimiter(flowLimit))

	data := make([]byte, payloadSize)
	if err := bootstrap.Push(ctx, func(p testcp.StreamTest_push_Params) error {
		return p.SetData(data)
	}); err != nil {
		b.Fatal(err)
	}
	if err := bootstrap.WaitStreaming(); err != nil {
		b.Fatal(err)
	}

	writes.Store(0)
	wireBytes.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < batchSize; j++ {
			err := bootstrap.Push(ctx, func(p testcp.StreamTest_push_Params) error {
				return p.SetData(data)
			})
			if err != nil {
				b.Fatalf("Streaming call #%v failed: %v", j, err)
			}
		}
		if err := bootstrap.WaitStreaming(); err != nil {
			b.Fatalf("WaitStreaming failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(writes.Load())/float64(b.N), "writes/op")
	b.ReportMetric(float64(wireBytes.Load())/float64(b.N), "wire-B/op")
}

type countingConn struct {
	net.Conn
	writes *atomic.Int64
	bytes  *atomic.Int64
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.writes.Add(1)
		c.bytes.Add(int64(n))
	}
	return n, err
}

type benchGroupedCodec struct {
	rwc     io.ReadWriteCloser
	dec     *capnp.Decoder
	wmu     sync.Mutex
	buf     *bufio.Writer
	enc     *capnp.Encoder
	grouped bool
}

func (c *benchGroupedCodec) Decode() (*capnp.Message, error) {
	return c.dec.Decode()
}

func (c *benchGroupedCodec) Encode(msg *capnp.Message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.enc.Encode(msg); err != nil {
		return err
	}
	if c.grouped {
		return nil
	}
	return c.buf.Flush()
}

func (c *benchGroupedCodec) Close() error {
	return c.rwc.Close()
}

type benchGroupedTransport struct {
	rpc.Transport
	codec *benchGroupedCodec
}

func newBenchGroupedTransport(rwc io.ReadWriteCloser) *benchGroupedTransport {
	bw := bufio.NewWriterSize(rwc, 32*1024)
	codec := &benchGroupedCodec{
		rwc: rwc,
		dec: capnp.NewDecoder(bufio.NewReaderSize(rwc, 32*1024)),
		buf: bw,
		enc: capnp.NewEncoder(bw),
	}
	return &benchGroupedTransport{
		Transport: transport.New(codec),
		codec:     codec,
	}
}

func (t *benchGroupedTransport) BeginGroup() {
	t.codec.wmu.Lock()
	t.codec.grouped = true
	t.codec.wmu.Unlock()
}

func (t *benchGroupedTransport) EndGroup() error {
	t.codec.wmu.Lock()
	defer t.codec.wmu.Unlock()
	t.codec.grouped = false
	return t.codec.buf.Flush()
}
