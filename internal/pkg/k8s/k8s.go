// Package k8s contains Kubernetes related logic.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/golang-jwt/jwt/v5"
	"github.com/joho/godotenv"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	cpv1 "k8s.io/kubelet/pkg/apis/credentialprovider/v1"

	"github.com/cri-o/crio-credential-provider/internal/pkg/logger"
)

const k8sClaimKey = "kubernetes.io"

var (
	errRequestEmpty       = errors.New("request is empty")
	errTokenEmpty         = errors.New("request service account token is empty")
	errNoNamespaceInClaim = errors.New("no namespace found in kubernetes claim")
	errNamespaceNotString = errors.New("namespace is not a string object")
	errNoK8sClaimMap      = errors.New("kubernetes.io claim does not contain a map")
)

// ExtractNamespace extracts the namespace from the provided credential provider request.
func ExtractNamespace(req *cpv1.CredentialProviderRequest) (string, error) {
	if req == nil {
		return "", errRequestEmpty
	}

	if req.ServiceAccountToken == "" {
		return "", errTokenEmpty
	}

	// Use a reusable parser to avoid allocations
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())

	claims := jwt.MapClaims{}
	if _, _, err := parser.ParseUnverified(req.ServiceAccountToken, claims); err != nil {
		return "", fmt.Errorf("unable to parse JWT token: %w", err)
	}

	k8sClaim, ok := claims[k8sClaimKey]
	if !ok {
		return "", fmt.Errorf("no %s claim name in JWT claims found", k8sClaimKey)
	}

	k8sClaimMap, ok := k8sClaim.(map[string]any)
	if !ok {
		return "", errNoK8sClaimMap
	}

	namespaceAny, ok := k8sClaimMap["namespace"]
	if !ok {
		return "", errNoNamespaceInClaim
	}

	namespace, ok := namespaceAny.(string)
	if !ok {
		return "", errNamespaceNotString
	}

	return namespace, nil
}

// ClientFunc is the function for retrieving the Kubernetes client.
type ClientFunc func(token string) (kubernetes.Interface, error)

// NewClientFunc creates clients authenticated with each request's service account token.
func NewClientFunc(kubeletKubeconfig, configDir, localCAFile string) ClientFunc {
	return func(token string) (kubernetes.Interface, error) {
		cfg, err := apiServerConfig(kubeletKubeconfig, configDir, localCAFile)
		if err != nil {
			return nil, err
		}

		cfg.BearerToken = token

		client, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("creating Kubernetes client for %q: %w", cfg.Host, err)
		}

		return client, nil
	}
}

func apiServerConfig(kubeletKubeconfig, configDir, localCAFile string) (*rest.Config, error) {
	// kubeadm writes the kubelet's API client kubeconfig to /etc/kubernetes/kubelet.conf.
	for _, path := range []string{kubeletKubeconfig, filepath.Join(configDir, "kubelet.conf")} {
		kubeconfig, err := clientcmd.LoadFromFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("loading kubelet kubeconfig %q: %w", path, err)
		}

		current := kubeconfig.Contexts[kubeconfig.CurrentContext]
		if current == nil {
			return nil, fmt.Errorf("current context %q missing from kubelet kubeconfig %q", kubeconfig.CurrentContext, path)
		}

		cluster := kubeconfig.Clusters[current.Cluster]
		if cluster == nil {
			return nil, fmt.Errorf("cluster %q missing from kubelet kubeconfig %q", current.Cluster, path)
		}

		server, err := url.Parse(cluster.Server)
		if err != nil || server.Scheme != "https" || server.Hostname() == "" || server.User != nil {
			return nil, fmt.Errorf("cluster %q in %q must specify an HTTPS server URL without user information", current.Cluster, path)
		}

		logger.L().Printf("Using API server from kubelet kubeconfig %q", path)

		// Only copy server trust settings. The pod's token supplies the client identity.
		return &rest.Config{
			Host: cluster.Server,
			TLSClientConfig: rest.TLSClientConfig{
				CAData:     cluster.CertificateAuthorityData,
				CAFile:     clientcmdapi.ResolvePath(cluster.CertificateAuthority, filepath.Dir(path)),
				ServerName: cluster.TLSServerName,
			},
		}, nil
	}

	// Use the local cluster's separate CA file only when both kubeconfigs are absent.
	return &rest.Config{
		Host:            "https://" + APIServerHost(configDir),
		TLSClientConfig: rest.TLSClientConfig{CAFile: localCAFile},
	}, nil
}

// RetrieveSecrets lists Docker config Secrets in the requested namespace.
func RetrieveSecrets(ctx context.Context, clientFunc ClientFunc, token, namespace string) (*corev1.SecretList, error) {
	client, err := clientFunc(token)
	if err != nil {
		return nil, err
	}

	secrets, err := client.CoreV1().
		Secrets(namespace).
		List(ctx, metav1.ListOptions{FieldSelector: "type=" + string(corev1.SecretTypeDockerConfigJson)})
	if err != nil {
		return nil, fmt.Errorf("unable to retrieve secrets: %w", err)
	}

	return secrets, nil
}

// APIServerHost can be used to retrieve the API server host:port combination
// from either /etc/kubernetes/apiserver-url.env or falling back to the default
// localhost:6443 one.
func APIServerHost(rootDir string) string {
	const (
		defaultHost             = "localhost:6443"
		defaultAPIServerEnvFile = "apiserver-url.env"
	)

	if !filepath.IsAbs(rootDir) {
		logger.L().Printf("Provided API server config dir %q is not an absolute path", rootDir)

		return defaultHost
	}

	envFilePath := filepath.Join(rootDir, defaultAPIServerEnvFile)

	envMap, err := godotenv.Read(envFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			logger.L().Printf("Unable to find env file %q, using default API server host: %s", envFilePath, defaultHost)
		} else {
			logger.L().Printf("Unable to read env file %q, using default API server host: %s", envFilePath, defaultHost)
		}

		return defaultHost
	}

	serviceHost := envMap["KUBERNETES_SERVICE_HOST"]
	servicePort := envMap["KUBERNETES_SERVICE_PORT"]

	if serviceHost == "" || servicePort == "" {
		logger.L().Printf("Env file %q missing KUBERNETES_SERVICE_HOST or KUBERNETES_SERVICE_PORT, using default API server host: %s", envFilePath, defaultHost)

		return defaultHost
	}

	host := serviceHost + ":" + servicePort
	logger.L().Printf("Using API server host: %s", host)

	return host
}
