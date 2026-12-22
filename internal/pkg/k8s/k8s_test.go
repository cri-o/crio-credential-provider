package k8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	cpv1 "k8s.io/kubelet/pkg/apis/credentialprovider/v1"
)

var (
	// Cache the ECDSA key to avoid expensive key generation for every test.
	testECDSAKey     *ecdsa.PrivateKey
	testECDSAKeyOnce sync.Once
)

func getTestECDSAKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	testECDSAKeyOnce.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		testECDSAKey = key
	})

	return testECDSAKey
}

func TestExtractNamespace(t *testing.T) {
	t.Parallel()

	prepareToken := func(claims jwt.MapClaims) string {
		token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
		key := getTestECDSAKey(t)

		tokenString, err := token.SignedString(key)
		require.NoError(t, err)

		return tokenString
	}

	for name, tc := range map[string]struct {
		req               *cpv1.CredentialProviderRequest
		shouldErr         bool
		expectedNamespace string
	}{
		"success": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: prepareToken(jwt.MapClaims{
					k8sClaimKey: map[string]any{
						"namespace": "default",
					},
				}),
			},
			expectedNamespace: "default",
		},
		"failed with empty request": {
			shouldErr: true,
		},
		"failed with empty service account token": {
			req:       &cpv1.CredentialProviderRequest{},
			shouldErr: true,
		},
		"failed with invalid service account token": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: "wrong",
			},
			shouldErr: true,
		},
		"failed with no kubernetes claim available": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: prepareToken(jwt.MapClaims{}),
			},
			shouldErr: true,
		},
		"failed with no kubernetes claim map": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: prepareToken(jwt.MapClaims{
					k8sClaimKey: "wrong",
				}),
			},
			shouldErr: true,
		},
		"failed with no namespace found": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: prepareToken(jwt.MapClaims{
					k8sClaimKey: map[string]any{},
				}),
			},
			shouldErr: true,
		},
		"failed with invalid namespace object": {
			req: &cpv1.CredentialProviderRequest{
				ServiceAccountToken: prepareToken(jwt.MapClaims{
					k8sClaimKey: map[string]any{
						"namespace": 1,
					},
				}),
			},
			shouldErr: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			namespace, err := ExtractNamespace(tc.req)
			if tc.shouldErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedNamespace, namespace)
			}
		})
	}
}

func TestRetrieveSecrets(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		clientFunc    ClientFunc
		namespace     string
		setupClient   func() kubernetes.Interface
		shouldErr     bool
		expectedCount int
	}{
		"success with secrets": {
			namespace: "default",
			setupClient: func() kubernetes.Interface {
				return fake.NewClientset(
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "secret1",
							Namespace: "default",
						},
						Type: corev1.SecretTypeDockerConfigJson,
					},
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "secret2",
							Namespace: "default",
						},
						Type: corev1.SecretTypeDockerConfigJson,
					},
				)
			},
			expectedCount: 2,
		},
		"success with no secrets": {
			namespace: "empty",
			setupClient: func() kubernetes.Interface {
				return fake.NewClientset()
			},
			expectedCount: 0,
		},
		"error from client func": {
			namespace: "default",
			clientFunc: func(_ string) (kubernetes.Interface, error) {
				return nil, errors.New("client creation failed")
			},
			shouldErr: true,
		},
		"error listing secrets": {
			namespace: "default",
			setupClient: func() kubernetes.Interface {
				client := fake.NewClientset()
				// Inject an error by using a reactor that returns an error
				client.PrependReactor("list", "secrets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("failed to list secrets")
				})

				return client
			},
			shouldErr: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientFunc := tc.clientFunc
			if clientFunc == nil && tc.setupClient != nil {
				client := tc.setupClient()
				clientFunc = func(_ string) (kubernetes.Interface, error) {
					return client, nil
				}
			}

			secrets, err := RetrieveSecrets(context.Background(), clientFunc, "test-token", tc.namespace)
			if tc.shouldErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Len(t, secrets.Items, tc.expectedCount)
			}
		})
	}
}

func TestAPIServerHost(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		rootDir      string
		setupEnvFile bool
		envContent   string
		expected     string
	}{
		"success with absolute path and valid env file": {
			rootDir:      t.TempDir(),
			setupEnvFile: true,
			envContent:   "KUBERNETES_SERVICE_HOST=api.example.com\nKUBERNETES_SERVICE_PORT=6443",
			expected:     "api.example.com:6443",
		},
		"success with different port": {
			rootDir:      t.TempDir(),
			setupEnvFile: true,
			envContent:   "KUBERNETES_SERVICE_HOST=k8s.local\nKUBERNETES_SERVICE_PORT=8443",
			expected:     "k8s.local:8443",
		},
		"non-absolute path returns default": {
			rootDir:  "relative/path",
			expected: "localhost:6443",
		},
		"missing env file returns default": {
			rootDir:      t.TempDir(),
			setupEnvFile: false,
			expected:     "localhost:6443",
		},
		"empty env file returns default": {
			rootDir:      t.TempDir(),
			setupEnvFile: true,
			envContent:   "",
			expected:     "localhost:6443",
		},
		"partial env vars host only returns default": {
			rootDir:      t.TempDir(),
			setupEnvFile: true,
			envContent:   "KUBERNETES_SERVICE_HOST=partial.host",
			expected:     "localhost:6443",
		},
		"partial env vars port only returns default": {
			rootDir:      t.TempDir(),
			setupEnvFile: true,
			envContent:   "KUBERNETES_SERVICE_PORT=9443",
			expected:     "localhost:6443",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tc.setupEnvFile {
				envFilePath := filepath.Join(tc.rootDir, "apiserver-url.env")
				err := os.WriteFile(envFilePath, []byte(tc.envContent), 0o600)
				require.NoError(t, err)
			}

			result := APIServerHost(tc.rootDir)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestKubeletKubeconfigTLS(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer pod-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v1/namespaces/workload/secrets", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprint(w, `{"apiVersion":"v1","kind":"SecretList","items":[]}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "kubeconfig")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: worker
contexts:
- name: worker
  context: {cluster: active, user: kubelet}
clusters:
- name: unused
  cluster: {server: "https://unused.invalid"}
- name: active
  cluster:
    server: %s
    certificate-authority-data: %s
users:
- name: kubelet
  user:
    client-certificate: missing-kubelet-client.pem
    client-key: missing-kubelet-client.pem
    token: kubelet-token
`, server.URL, base64.StdEncoding.EncodeToString(ca))
	require.NoError(t, os.WriteFile(path, []byte(kubeconfig), 0o600))

	clientFunc := NewClientFunc(path, dir, filepath.Join(dir, "missing-local-ca.crt"))
	_, err := RetrieveSecrets(t.Context(), clientFunc, "pod-token", "workload")
	require.NoError(t, err)

	// A changed server name in the kubeconfig must be checked on the next request.
	kubeconfig = strings.Replace(kubeconfig, "    certificate-authority-data:", "    tls-server-name: wrong.invalid\n    certificate-authority-data:", 1)
	require.NoError(t, os.WriteFile(path, []byte(kubeconfig), 0o600))
	_, err = RetrieveSecrets(t.Context(), clientFunc, "pod-token", "workload")
	require.ErrorAs(t, err, new(x509.HostnameError))
}

func TestAPIServerConfig(t *testing.T) {
	t.Parallel()

	t.Run("fallback to local cert file", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		caFile := filepath.Join(dir, "server-ca.crt")
		cfg, err := apiServerConfig(filepath.Join(dir, "kubeconfig"), dir, caFile)
		require.NoError(t, err)
		assert.Equal(t, &rest.Config{Host: "https://localhost:6443", TLSClientConfig: rest.TLSClientConfig{CAFile: caFile}}, cfg)
	})

	dir := t.TempDir()
	openshift := filepath.Join(dir, "kubeconfig")
	caFile := filepath.Join(dir, "server-ca.crt")

	const kubeadm = `apiVersion: v1
kind: Config
current-context: node
contexts:
- name: node
  context: {cluster: local}
clusters:
- name: local
  cluster: {server: "https://api.example:6443", certificate-authority: pki/ca.crt}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubelet.conf"), []byte(kubeadm), 0o600))
	cfg, err := apiServerConfig(openshift, dir, caFile)
	require.NoError(t, err)
	assert.Equal(t, "https://api.example:6443", cfg.Host)
	assert.Equal(t, filepath.Join(dir, "pki", "ca.crt"), cfg.CAFile)

	t.Run("kubeconfig omits CA file and data", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "kubeconfig")
		withoutCA := strings.Replace(kubeadm, ", certificate-authority: pki/ca.crt", "", 1)
		require.NoError(t, os.WriteFile(path, []byte(withoutCA), 0o600))
		cfg, err := apiServerConfig(path, dir, caFile)
		require.NoError(t, err)
		assert.Equal(t, &rest.Config{Host: "https://api.example:6443"}, cfg)
	})

	t.Run("kubeconfig references a missing CA file", func(t *testing.T) {
		t.Parallel()

		nodeDir := t.TempDir()
		path := filepath.Join(nodeDir, "kubeconfig")
		require.NoError(t, os.WriteFile(path, []byte(kubeadm), 0o600))
		clientFunc := NewClientFunc(path, dir, caFile)
		_, err := RetrieveSecrets(t.Context(), clientFunc, "pod-token", "workload")
		require.ErrorIs(t, err, os.ErrNotExist)
		require.ErrorContains(t, err, `creating Kubernetes client for "https://api.example:6443"`)
		require.ErrorContains(t, err, filepath.Join(nodeDir, "pki", "ca.crt"))
	})

	for name, invalid := range map[string]string{
		"missing context": strings.Replace(kubeadm, "current-context: node", "current-context: unknown", 1),
		"missing cluster": strings.Replace(kubeadm, "cluster: local", "cluster: unknown", 1),
		"HTTP server":     strings.Replace(kubeadm, "https://", "http://", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "kubeconfig")
			require.NoError(t, os.WriteFile(path, []byte(invalid), 0o600))
			_, err := apiServerConfig(path, dir, caFile)
			require.ErrorContains(t, err, path)
		})
	}
}
