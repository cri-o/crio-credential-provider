// Package config contains variables which can be adjusted at build time.
package config

var (
	// RegistriesConfPath is the default path for registries.conf.
	RegistriesConfPath = "/etc/containers/registries.conf"

	// AuthDir is the default path for CRI-O's namespaced auth feature.
	AuthDir = "/etc/crio/auth"

	// KubeletAuthFilePath is the main path for the kubelet global auth file.
	KubeletAuthFilePath = "/var/lib/kubelet/config.json"

	// KubeletKubeconfigPath is the kubelet's active kubeconfig on OpenShift nodes.
	KubeletKubeconfigPath = "/var/lib/kubelet/kubeconfig"

	// KubernetesConfigDir is the configuration directory for Kubernetes.
	KubernetesConfigDir = "/etc/kubernetes"

	// KubernetesCAFilePath is the path to the Kubernetes API server CA bundle.
	KubernetesCAFilePath = "/var/run/kubernetes/server-ca.crt"
)
