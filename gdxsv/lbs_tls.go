package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"go.uber.org/zap"
)

const lobbyTLSHandshakeTimeout = 10 * time.Second

// loadLobbyTLSConfig loads certFile (PEM: the server certificate, then the CA certificate whose
// key the clients pin) and keyFile (the server key).
func loadLobbyTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if len(cert.Certificate) < 2 {
		return nil, fmt.Errorf("%s: %d certificate(s), want the server certificate and the CA certificate", certFile, len(cert.Certificate))
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// ServeTLS needs ListenAndServe running: that one owns the event loop and the UDP socket.
func (lbs *Lbs) ServeTLS(listener net.Listener, conf *tls.Config) {
	logger.Info("lbs.ServeTLS", zap.String("addr", listener.Addr().String()))
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			logger.Error("failed to accept tls", zap.Error(err))
			continue
		}
		logger.Info("a new tls connection open", zap.String("addr", conn.RemoteAddr().String()))
		go lbs.serveTLSConn(tls.Server(conn, conf))
	}
}

func (lbs *Lbs) serveTLSConn(conn *tls.Conn) {
	if err := conn.SetDeadline(time.Now().Add(lobbyTLSHandshakeTimeout)); err != nil {
		logger.Info("tls set deadline", zap.String("addr", conn.RemoteAddr().String()), zap.Error(err))
		conn.Close()
		return
	}
	if err := conn.Handshake(); err != nil {
		logger.Info("tls handshake", zap.String("addr", conn.RemoteAddr().String()), zap.Error(err))
		conn.Close()
		return
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		logger.Info("tls clear deadline", zap.String("addr", conn.RemoteAddr().String()), zap.Error(err))
		conn.Close()
		return
	}
	lbs.NewPeer(conn).serve()
}

func (lbs *Lbs) ListenAndServeTLS(addr string, conf *tls.Config) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatal("net.Listen tls", zap.Error(err))
	}
	lbs.ServeTLS(listener, conf)
}
