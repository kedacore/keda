/*
Copyright 2022 The KEDA Authors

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

package metricsservice

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling"
	"github.com/kedacore/keda/v2/pkg/scaling"
)

func TestMetricsServiceTransport(t *testing.T) {
	const authority = "metrics.example.test"
	certDir := writeMetricsServiceTestCertificates(t, authority)

	for _, tt := range []struct {
		name            string
		plaintextClient bool
		plaintextServer bool
	}{
		{name: "mutual TLS"},
		{name: "plaintext without certificates", plaintextClient: true, plaintextServer: true},
		{name: "plaintext client and TLS server", plaintextClient: true},
		{name: "TLS client and plaintext server", plaintextServer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			mockHandler := mock_scaling.NewMockScaleHandler(gomock.NewController(t))
			var handler scaling.ScaleHandler = mockHandler
			if tt.plaintextClient == tt.plaintextServer {
				mockHandler.EXPECT().GetScaledObjectMetrics(gomock.Any(), "scaled-object", "test-ns", "metric").DoAndReturn(
					func(ctx context.Context, _, _, _ string) (*external_metrics.ExternalMetricValueList, error) {
						// The authority can be used for proxy routing even without TLS.
						if authorities := metadata.ValueFromIncomingContext(ctx, ":authority"); len(authorities) != 1 || authorities[0] != authority {
							return nil, status.Errorf(codes.InvalidArgument, "unexpected authority: %v", authorities)
						}
						return &external_metrics.ExternalMetricValueList{Items: []external_metrics.ExternalMetricValue{{
							MetricName: "metric",
							Timestamp:  metav1.Now(),
							Value:      resource.MustParse("10"),
						}}}, nil
					})
			}

			certsReady := make(chan struct{})
			server := NewGrpcServer(&handler, "", certDir, certsReady)
			if tt.plaintextServer {
				server = NewGrpcServerWithTransport(&handler, "", t.TempDir(), certsReady, true)
			} else {
				close(certsReady)
			}
			grpcServer, err := server.newServer(ctx)
			require.NoError(t, err)
			t.Cleanup(grpcServer.Stop)

			listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			go func() { _ = grpcServer.Serve(listener) }()

			clientMetrics := grpcprom.NewClientMetrics()
			var client *GrpcClient
			if tt.plaintextClient {
				client, err = NewGrpcClientWithTransport(ctx, listener.Addr().String(), t.TempDir(), authority, "", clientMetrics, false, true)
			} else {
				client, err = NewGrpcClient(ctx, listener.Addr().String(), certDir, authority, "", clientMetrics, false)
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.connection.Close() })

			metrics, err := client.GetMetrics(ctx, "scaled-object", "test-ns", "metric")
			if tt.plaintextClient != tt.plaintextServer {
				require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Len(t, metrics.Items, 1)
			require.Equal(t, "metric", metrics.Items[0].MetricName)
			require.EqualValues(t, 10, metrics.Items[0].Value.Value())
		})
	}
}

func writeMetricsServiceTestCertificates(t *testing.T, authority string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{authority},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), certPEM, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	return dir
}
