package oracle

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// TestRun_ResolvesOracleRowsOnly pins that the Oracle listener only ever dials
// an Oracle row. run() opens the upstream connection and relays the client's
// TNS bytes before any authentication, so naming a PostgreSQL row as the
// SERVICE_NAME used to make dbbat connect to that row's host and port.
//
// Each row points at a local listener standing in for its upstream: whether
// that listener receives a connection is what "dials" means here.
//
// Only dbbat's own PostgreSQL store is involved (no Oracle), as in
// TestResolveDatabase_SharedServiceName.
func TestRun_ResolvesOracleRowsOnly(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataStore := newOracleTestStore(t)

	serverKey := make([]byte, 32)
	for i := range serverKey {
		serverKey[i] = byte(0x3C + i)
	}

	mkRow := func(t *testing.T, name, protocol string, port int, service *string) {
		t.Helper()

		_, err := dataStore.CreateServer(ctx, &store.Server{
			Name:              name,
			Host:              "127.0.0.1",
			Port:              port,
			DatabaseName:      name,
			OracleServiceName: service,
			Username:          "system",
			Password:          "secret",
			Protocol:          protocol,
		}, serverKey)
		require.NoError(t, err)
	}

	// runSession drives run() for a client sending a Connect naming service,
	// and returns the client end of the socket and run()'s result channel.
	runSession := func(t *testing.T, service string) (net.Conn, <-chan error) {
		t.Helper()

		client, server := newPipeConns(t)

		s := newTestErrorSession(t, server)
		s.store = dataStore
		s.connectionUID = uuid.Nil
		s.preAuthTimeout = 5 * time.Second

		errCh := make(chan error, 1)
		go func() { errCh <- s.run() }()

		go func() {
			_, _ = client.Write(encodeTNSPacket(TNSPacketTypeConnect, buildTestTNSConnect(service)))
		}()

		return client, errCh
	}

	waitRun := func(t *testing.T, errCh <-chan error) error {
		t.Helper()

		select {
		case err := <-errCh:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("run() did not return")

			return nil
		}
	}

	t.Run("a PostgreSQL row is refused ORA-12514 and never dialed", func(t *testing.T) {
		t.Parallel()

		upstream := newUpstreamProbe(t)
		mkRow(t, "pg_behind_oracle_listener", store.ProtocolPostgreSQL, upstream.port(), nil)

		client, errCh := runSession(t, "pg_behind_oracle_listener")

		pkt, err := readTNSPacket(client)
		require.NoError(t, err)
		assert.Contains(t, string(pkt.Payload), "ERR=12514")

		require.ErrorIs(t, waitRun(t, errCh), ErrServerNotFound)
		assert.False(t, upstream.dialed(), "the PostgreSQL row's host:port must not be dialed")
	})

	t.Run("an Oracle row named directly is dialed and relayed", func(t *testing.T) {
		t.Parallel()

		upstream := newUpstreamProbe(t)
		mkRow(t, "ora_named_directly", store.ProtocolOracle, upstream.port(), nil)

		client, errCh := runSession(t, "ora_named_directly")

		conn := upstream.accept(t)
		pkt, err := readTNSPacket(conn)
		require.NoError(t, err)
		assert.Equal(t, TNSPacketTypeConnect, pkt.Type, "the client's Connect is relayed upstream")
		_ = conn.Close()
		_ = client.Close()

		require.Error(t, waitRun(t, errCh), "the stand-in upstream hung up")
	})

	t.Run("the raw service-name fallback skips a same-named PostgreSQL row", func(t *testing.T) {
		t.Parallel()

		const shadowed = "pg_shadowing_service"

		pgProbe := newUpstreamProbe(t)
		oraProbe := newUpstreamProbe(t)

		service := shadowed
		mkRow(t, shadowed, store.ProtocolPostgreSQL, pgProbe.port(), nil)
		mkRow(t, "ora_with_shared_service", store.ProtocolOracle, oraProbe.port(), &service)

		client, errCh := runSession(t, shadowed)

		conn := oraProbe.accept(t)
		pkt, err := readTNSPacket(conn)
		require.NoError(t, err)
		assert.Equal(t, TNSPacketTypeConnect, pkt.Type)
		_ = conn.Close()
		_ = client.Close()

		require.Error(t, waitRun(t, errCh))
		assert.False(t, pgProbe.dialed(), "the PostgreSQL row of the same name must not be dialed")
	})
}

// upstreamProbe is a local TCP listener standing in for a server row's upstream.
type upstreamProbe struct {
	ln *net.TCPListener
}

func newUpstreamProbe(t *testing.T) *upstreamProbe {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	tcp, ok := ln.(*net.TCPListener)
	require.True(t, ok)

	return &upstreamProbe{ln: tcp}
}

func (p *upstreamProbe) port() int {
	addr, _ := p.ln.Addr().(*net.TCPAddr)

	return addr.Port
}

func (p *upstreamProbe) accept(t *testing.T) net.Conn {
	t.Helper()

	require.NoError(t, p.ln.SetDeadline(time.Now().Add(10*time.Second)))

	conn, err := p.ln.Accept()
	require.NoError(t, err, "the upstream should have been dialed")
	t.Cleanup(func() { _ = conn.Close() })

	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	return conn
}

// dialed reports whether a connection is waiting in the backlog. Called once
// run() has returned, so any dial it made has already completed.
func (p *upstreamProbe) dialed() bool {
	_ = p.ln.SetDeadline(time.Now().Add(200 * time.Millisecond))

	conn, err := p.ln.Accept()
	if err != nil {
		return false
	}

	_ = conn.Close()

	return true
}
