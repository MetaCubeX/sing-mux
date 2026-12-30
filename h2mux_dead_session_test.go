package mux

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/sing/common/logger"
	M "github.com/metacubex/sing/common/metadata"
	N "github.com/metacubex/sing/common/network"
)

// silentConn can be dropped the way a phone network drops it: writes still
// succeed, nothing arrives any more, and there is no FIN or RST.
type silentConn struct {
	net.Conn
	dead   atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func (c *silentConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.dead.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.dead.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *silentConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type silentDialer struct {
	service *Service
	access  sync.Mutex
	conns   []*silentConn
}

func (d *silentDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	client, server := net.Pipe()
	go d.service.NewConnection(context.Background(), server, M.Metadata{})
	conn := &silentConn{Conn: client, closed: make(chan struct{})}
	d.access.Lock()
	defer d.access.Unlock()
	d.conns = append(d.conns, conn)
	return conn, nil
}

func (d *silentDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unused")
}

func (d *silentDialer) drop() int {
	d.access.Lock()
	defer d.access.Unlock()
	for _, conn := range d.conns {
		conn.dead.Store(true)
	}
	return len(d.conns)
}

type echoHandler struct{}

func (echoHandler) NewConnection(ctx context.Context, conn net.Conn, metadata M.Metadata) error {
	_, err := io.Copy(conn, conn)
	return err
}

func (echoHandler) NewPacketConnection(ctx context.Context, conn N.PacketConn, metadata M.Metadata) error {
	return errors.New("unused")
}

// When the network silently drops every pooled connection, new requests must
// soon get a new one instead of being sent into the dead sessions.
func TestH2MuxReplacesDeadSession(t *testing.T) {
	t.Parallel()

	service, err := NewService(ServiceOptions{
		NewStreamContext: func(ctx context.Context, conn net.Conn) context.Context { return ctx },
		Logger:           logger.NOP(),
		Handler:          echoHandler{},
	})
	if err != nil {
		t.Fatal(err)
	}
	dialer := &silentDialer{service: service}
	client, err := NewClient(Options{
		Dialer:         dialer,
		Logger:         logger.NOP(),
		Protocol:       "h2mux",
		MaxConnections: 2,
		MinStreams:     8,
		Padding:        true,
		TCPTimeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	request := func() error {
		conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
		if err != nil {
			return err
		}
		defer conn.Close()
		result := make(chan error, 1)
		go func() {
			if _, err := conn.Write([]byte("ping")); err != nil {
				result <- err
				return
			}
			_, err := io.ReadFull(conn, make([]byte, 4))
			result <- err
		}()
		select {
		case err = <-result:
			return err
		case <-time.After(10 * time.Second):
			return errors.New("timeout")
		}
	}
	if err = request(); err != nil {
		t.Fatal(err)
	}

	// let the pooled connection go idle, as it is when a phone leaves Wi-Fi
	time.Sleep(500 * time.Millisecond)
	pooled := dialer.drop()
	start := time.Now()
	recovered := make(chan time.Duration, 1)
	go func() {
		// one new request per second, like an app that keeps retrying
		for ; time.Since(start) < time.Minute; time.Sleep(time.Second) {
			go func() {
				if request() == nil {
					select {
					case recovered <- time.Since(start):
					default:
					}
				}
			}()
		}
	}()
	select {
	case took := <-recovered:
		t.Logf("dropped %d connection(s), requests work again after %.1fs", pooled, took.Seconds())
		if took > 15*time.Second {
			t.Fatal("dead session kept taking new requests for too long")
		}
	case <-time.After(70 * time.Second):
		t.Fatal("no request got through for 70s")
	}
}
