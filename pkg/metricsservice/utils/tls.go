/*
Copyright 2023 The KEDA Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"google.golang.org/grpc/credentials"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

var log = logf.Log.WithName("grpc_server_certificates")

type tlsMaterial struct {
	sync.RWMutex
	pool        *x509.CertPool
	certificate tls.Certificate
}

func (m *tlsMaterial) config(server bool) *tls.Config {
	m.RLock()
	defer m.RUnlock()
	config := &tls.Config{
		MinVersion:   kedautil.GetServiceMinTLSVersion(),
		CipherSuites: kedautil.GetServiceTLSCipherList(),
		Certificates: []tls.Certificate{m.certificate},
	}
	if server {
		config.ClientAuth = tls.RequireAndVerifyClientCert
		config.ClientCAs = m.pool
	} else {
		config.RootCAs = m.pool
	}
	return config
}

// dynamicTLSCredentials snapshots the current certificate and CA pool for each
// connection, so both client and server handshakes observe certificate rotation.
type dynamicTLSCredentials struct {
	material *tlsMaterial
	server   bool
}

func (c *dynamicTLSCredentials) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return credentials.NewTLS(c.material.config(c.server)).ClientHandshake(ctx, authority, rawConn)
}

func (c *dynamicTLSCredentials) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return credentials.NewTLS(c.material.config(c.server)).ServerHandshake(rawConn)
}

func (c *dynamicTLSCredentials) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "tls"}
}

func (c *dynamicTLSCredentials) Clone() credentials.TransportCredentials {
	return &dynamicTLSCredentials{material: c.material, server: c.server}
}

func (c *dynamicTLSCredentials) OverrideServerName(string) error {
	return errors.New("overriding server name is not supported; use grpc.WithAuthority")
}

// trustSystemCAPoolEnvVar restores the behaviour before v2.21.2, where the system
// certificate pool was trusted in addition to the CA bundle. It has to be set on
// both the operator and the metrics server.
const trustSystemCAPoolEnvVar = "KEDA_SERVICE_TRUST_SYSTEM_CA_POOL"

// systemCertPool is a variable so tests can replace the host's certificate store.
var systemCertPool = x509.SystemCertPool

// buildCertPool creates a fresh x509.CertPool that contains only the PEM-encoded
// CA bundle at caPath. The system pool is not included by default: this pool
// authenticates the peers of the internal metrics gRPC service, and trusting
// public CAs lets any certificate they issued pass mutual TLS. With
// trustSystemPool the system pool is added back.
// A new pool is returned on every call so that stale entries never accumulate.
func buildCertPool(caPath string, trustSystemPool bool) (*x509.CertPool, error) {
	pemClientCA, err := os.ReadFile(caPath)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if trustSystemPool {
		if systemPool, _ := systemCertPool(); systemPool != nil {
			pool = systemPool.Clone()
		}
	}
	if !pool.AppendCertsFromPEM(pemClientCA) {
		return nil, fmt.Errorf("failed to add client CA's certificate")
	}
	return pool, nil
}

// LoadGrpcTLSCredentials reads the certificate from the given path and returns TLS transport credentials
func LoadGrpcTLSCredentials(ctx context.Context, certDir string, server bool) (credentials.TransportCredentials, error) {
	caPath := path.Join(certDir, "ca.crt")
	certPath := path.Join(certDir, "tls.crt")
	keyPath := path.Join(certDir, "tls.key")

	// Like the other KEDA_SERVICE_* TLS settings, this is resolved once and not
	// re-read when the certificates rotate.
	trustSystemPool, err := kedautil.ResolveOsEnvBool(trustSystemCAPoolEnvVar, false)
	if err != nil {
		return nil, fmt.Errorf("invalid value for %s: %w", trustSystemCAPoolEnvVar, err)
	}

	// Build initial CA pool
	initialPool, err := buildCertPool(caPath, trustSystemPool)
	if err != nil {
		return nil, err
	}

	// Load initial certificate and private key
	mTLSCertificate, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}

	// Start the watcher for cert updates
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	err = watcher.Add(certDir)
	if err != nil {
		return nil, err
	}

	material := &tlsMaterial{pool: initialPool, certificate: mTLSCertificate}

	go func() {
		log.V(1).Info("starting mTLS certificates monitoring")
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok { // Channel was closed (i.e. Watcher.Close() was called).
					log.Error(err, "watcher stopped")
					return
				}
				// We are only interested on Create changes on ..data dir
				// as kubernetes creates first a temp folder with the new
				// cert and then rename the whole folder.
				// This unix.IN_MOVED_TO is treated as fsnotify.Create
				if !event.Has(fsnotify.Create) ||
					!strings.HasSuffix(event.Name, "..data") {
					continue
				}
				log.V(1).Info("detected change on certificates, reloading")

				newPool, err := buildCertPool(caPath, trustSystemPool)
				if err != nil {
					log.Error(err, "error reading grpc ca certificate")
					continue
				}

				// Load certificate of the CA who signed client's certificate
				cert, err := tls.LoadX509KeyPair(certPath, keyPath)
				if err != nil {
					log.Error(err, "error reading grpc certificate")
					continue
				}
				material.Lock()
				material.pool = newPool
				material.certificate = cert
				material.Unlock()
				log.V(1).Info("grpc mTLS certificate and CA pool have been updated")

			case err, ok := <-watcher.Errors:
				if !ok { // Channel was closed (i.e. Watcher.Close() was called).
					log.Error(err, "watcher stopped")
					return
				}
				log.Error(err, "error reading grpc certificate changes")
			case <-ctx.Done():
				log.V(1).Info("stopping mTLS certificates monitoring")
				return
			}
		}
	}()

	return &dynamicTLSCredentials{material: material, server: server}, nil
}
