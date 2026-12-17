package core

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

func createIdentity(dir, role string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	usage := x509.ExtKeyUsageClientAuth
	if role == "server" {
		usage = x509.ExtKeyUsageServerAuth
	}
	cert := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: role + ".portrelay"},
		DNSNames: []string{role + ".portrelay"}, NotBefore: time.Now().Add(-5 * time.Minute),
		NotAfter: time.Now().AddDate(1, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		return err
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	base := filepath.Join(dir, role)
	if err = os.WriteFile(base+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		return err
	}
	return os.WriteFile(base+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644)
}

func initKeys() error {
	if err := os.Mkdir("keys", 0700); err != nil {
		return err
	}
	for _, role := range []string{"client", "server"} {
		if err := createIdentity("keys", role); err != nil {
			return err
		}
	}
	return nil
}

func identity(dir, role string) (*tls.Config, error) {
	own := filepath.Join(dir, "keys", role)
	cert, err := tls.LoadX509KeyPair(own+".crt", own+".key")
	if err != nil {
		return nil, err
	}
	peer := "server"
	if role == "server" {
		peer = "client"
	}
	data, err := os.ReadFile(filepath.Join(dir, "keys", peer+".crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("无法读取 %s 证书", peer)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	if role == "server" {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = pool
	} else {
		cfg.ServerName = "server.portrelay"
		cfg.RootCAs = pool
	}
	return cfg, nil
}
