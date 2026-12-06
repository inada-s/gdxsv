package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestCert(t *testing.T, cn string, isCA bool, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  isCA,
		BasicConstraintsValid: true,
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	must(t, err)
	cert, err := x509.ParseCertificate(der)
	must(t, err)
	return cert, key
}

// writeTestLobbyCert writes a server key and a certificate file holding the server
// certificate, then the CA certificate that signed it; pin is the CA's.
func writeTestLobbyCert(t *testing.T) (certFile, keyFile string, pin [32]byte) {
	t.Helper()
	ca, caKey := newTestCert(t, "lbs test ca", true, nil, nil)
	server, key := newTestCert(t, "lbs.test", false, ca, caKey)
	keyDer, err := x509.MarshalECPrivateKey(key)
	must(t, err)

	dir := t.TempDir()
	certFile = filepath.Join(dir, "lbs.crt")
	keyFile = filepath.Join(dir, "lbs.key")
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Raw}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})...)
	must(t, os.WriteFile(certFile, chain, 0600))
	must(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}), 0600))
	return certFile, keyFile, sha256.Sum256(ca.RawSubjectPublicKeyInfo)
}

func dialPinnedTLS(addr string, pin [32]byte) (*tls.Conn, error) {
	return tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) < 2 {
				return errors.New("no CA certificate")
			}
			leaf, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return err
			}
			ca, err := x509.ParseCertificate(rawCerts[1])
			if err != nil {
				return err
			}
			got := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
			if !bytes.Equal(got[:], pin[:]) {
				return errors.New("pin mismatch")
			}
			return leaf.CheckSignatureFrom(ca)
		},
	})
}

func TestLbs_TLSConfigNeedsCACertificate(t *testing.T) {
	cert, key := newTestCert(t, "lbs.test", false, nil, nil)
	keyDer, err := x509.MarshalECPrivateKey(key)
	must(t, err)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "lbs.crt"), filepath.Join(dir, "lbs.key")
	must(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0600))
	must(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}), 0600))
	if _, err := loadLobbyTLSConfig(certFile, keyFile); err == nil {
		t.Fatal("a certificate file without the CA certificate was accepted")
	}
}

func TestLbs_TLSLoginIntegration(t *testing.T) {
	certFile, keyFile, pin := writeTestLobbyCert(t)
	conf, err := loadLobbyTLSConfig(certFile, keyFile)
	must(t, err)

	lbs := NewLbs()
	defer lbs.Quit()
	go lbs.ListenAndServe(freeTCPAddr(t))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer listener.Close()
	go lbs.ServeTLS(listener, conf)

	var wrong [32]byte
	if c, err := dialPinnedTLS(listener.Addr().String(), wrong); err == nil {
		c.Close()
		t.Fatal("handshake passed with a wrong pin")
	}

	conn, err := dialPinnedTLS(listener.Addr().String(), pin)
	must(t, err)
	defer conn.Close()
	cli := &TestLbsClient{t: t, conn: conn}

	userID := loginFlowNewUser(t, cli, hexbytes("a1b2c3d5"))
	u, err := getDB().GetUser(userID)
	must(t, err)
	if u == nil || u.UserID != userID {
		t.Fatalf("user %q was not persisted", userID)
	}
}

func TestLbs_TLSPortRejectsPlainText(t *testing.T) {
	certFile, keyFile, _ := writeTestLobbyCert(t)
	conf, err := loadLobbyTLSConfig(certFile, keyFile)
	must(t, err)

	lbs := NewLbs()
	defer lbs.Quit()
	go lbs.ListenAndServe(freeTCPAddr(t))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer listener.Close()
	go lbs.ServeTLS(listener, conf)

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	must(t, err)
	defer conn.Close()
	_, err = conn.Write(NewClientCustom(lbsPlatformInfo).Writer().WriteString(samplePlatformInfo).Msg().Serialize())
	must(t, err)
	must(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	if n >= 12 && buf[0] != 0x15 {
		t.Fatalf("plain text client got a lobby reply: % x", buf[:n])
	}
}
