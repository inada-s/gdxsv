package main

import (
	"crypto/tls"
	"errors"
	"net"

	"go.uber.org/zap"
)

func loadLobbyTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// ServeTLS accepts lobby clients over TLS on a second port.
// The event loop and the UDP socket belong to ListenAndServe on the plain port.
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
		peer := lbs.NewPeer(tls.Server(conn, conf))
		go peer.serve()
	}
}

func (lbs *Lbs) ListenAndServeTLS(addr string, conf *tls.Config) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatal("net.Listen tls", zap.Error(err))
	}
	lbs.ServeTLS(listener, conf)
}
