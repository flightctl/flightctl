package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8syaml "sigs.k8s.io/yaml"
)

func TestRegistrySeedProfileDefaults(t *testing.T) {
	for _, tt := range []struct {
		profile string
		enabled bool
	}{
		{"community-el9", false},
		{"community-el10", false},
		{"rhem-el9", true},
		{"rhem-el10", true},
	} {
		t.Run(tt.profile, func(t *testing.T) {
			values, err := os.ReadFile(renderSeedProfile(t, tt.profile))
			require.NoError(t, err)
			var cfg config.Config
			require.NoError(t, k8syaml.Unmarshal(values, &cfg))
			require.NotNil(t, cfg.RegistryCredentials)
			require.Equal(t, tt.enabled, cfg.RegistryCredentials.Seed.Enabled)
		})
	}
}

func TestRegistrySeedHelmRendering(t *testing.T) {
	helmPath, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	downstream := renderSeedProfile(t, "rhem-el9")
	const seed = "registryCredentials.seed."
	for _, tt := range []struct {
		name      string
		profile   string
		openShift bool
		values    []string
		ref       *config.RegistrySeedSecretRef
		file      string
		wantError string
	}{
		{name: "When upstream defaults are used on OpenShift it should stay disabled", openShift: true},
		{name: "When registry seed values are absent it should stay disabled", values: []string{"registryCredentials=null"}},
		{
			name: "When RHEM defaults are used on OpenShift it should select the installation Secret", profile: downstream, openShift: true,
			ref: &config.RegistrySeedSecretRef{Namespace: "openshift-config", Name: "pull-secret", Key: ".dockerconfigjson"},
		},
		{
			name: "When a cross-namespace Secret is supplied it should use that ref on OpenShift", profile: downstream, openShift: true,
			values: []string{seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth"},
			ref:    &config.RegistrySeedSecretRef{Namespace: "install", Name: "custom", Key: "pull-auth"},
		},
		{
			name:   "When enabled with a Secret on Kubernetes it should use the explicit ref",
			values: []string{seed + "enabled=true", seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth"},
			ref:    &config.RegistrySeedSecretRef{Namespace: "install", Name: "custom", Key: "pull-auth"},
		},
		{
			name: "When explicitly disabled it should neither render acquisition config nor a Secret grant", profile: downstream, openShift: true,
			values: []string{seed + "enabled=false", seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth"},
		},
		{
			name: "When a file path is configured it should not grant Secret access", profile: downstream, openShift: true,
			values: []string{seed + "source.authFile=/run/auth.json"}, file: "/run/auth.json",
		},
		{
			name: "When enabled on Kubernetes without a source it should fail", profile: downstream,
			wantError: "requires exactly one of secretRef or authFile",
		},
		{
			name: "When an incomplete Secret is configured on OpenShift it should fail rather than default", profile: downstream, openShift: true,
			values: []string{seed + "source.secretRef.name=custom"}, wantError: "requires nonblank namespace, name, and key",
		},
		{
			name: "When both sources are configured it should fail", profile: downstream, openShift: true,
			values:    []string{seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth", seed + "source.authFile=/run/auth.json"},
			wantError: "requires exactly one of secretRef or authFile",
		},
		{
			name: "When an empty file path is configured it should fail rather than default", profile: downstream, openShift: true,
			values: []string{seed + "source.authFile="}, wantError: "authFile must be nonblank",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chart := filepath.Join("..", "..", "flightctl")
			args := []string{"template", "flightctl", chart, "--namespace", "runtime"}
			if tt.profile != "" {
				args = append(args, "--values", tt.profile)
			}
			args = append(args, "--values", filepath.Join(chart, "lint-values.yaml"), "--set-string", "global.enableOpenShiftExtensions=false")
			if tt.openShift {
				args = append(args, "--api-versions", "config.openshift.io/v1")
			}
			for _, value := range tt.values {
				args = append(args, "--set", value)
			}
			output, err := exec.CommandContext(t.Context(), helmPath, args...).CombinedOutput()
			if tt.wantError != "" {
				require.Error(t, err)
				require.Contains(t, string(output), tt.wantError)
				return
			}
			require.NoError(t, err, "%s", output)
			assertRegistrySeedManifests(t, string(output), tt.ref, tt.file)
		})
	}
}

func renderSeedProfile(t *testing.T, profile string) string {
	t.Helper()
	helmDir := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(helmDir, optsPath))
	require.NoError(t, err)
	var profiles map[string]templateContext
	require.NoError(t, yaml.Unmarshal(raw, &profiles))
	require.Contains(t, profiles, profile)
	ctx, err := selectProfile(profiles, "", profile)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, runTemplate(filepath.Join(helmDir, "flightctl", "values.yaml.gotmpl"), path, ctx))
	return path
}

func assertRegistrySeedManifests(t *testing.T, output string, ref *config.RegistrySeedSecretRef, file string) {
	t.Helper()
	const roleName = "flightctl-api-registry-seed-runtime"
	var roles []rbacv1.Role
	var bindings []rbacv1.RoleBinding
	var apiConfig string
	var apiDeployment *appsv1.Deployment
	decoder := yaml.NewDecoder(strings.NewReader(output))
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		var resource helmManifestResource
		require.NoError(t, doc.Decode(&resource))
		switch {
		case resource.Kind == "ConfigMap" && resource.Metadata.Name == "flightctl-api-config":
			apiConfig = resource.Data["config.yaml"]
		case resource.Kind == "Role" && resource.Metadata.Name == roleName:
			var role rbacv1.Role
			decodeKubernetesManifest(t, &doc, &role)
			roles = append(roles, role)
		case resource.Kind == "RoleBinding" && resource.Metadata.Name == roleName:
			var binding rbacv1.RoleBinding
			decodeKubernetesManifest(t, &doc, &binding)
			bindings = append(bindings, binding)
		case resource.Kind == "ClusterRole" && resource.Metadata.Name == "flightctl-api-runtime":
			var role rbacv1.ClusterRole
			decodeKubernetesManifest(t, &doc, &role)
			for _, rule := range role.Rules {
				require.NotContains(t, rule.Resources, "secrets")
				require.NotContains(t, rule.Resources, "*")
			}
		case resource.Kind == "Deployment" && resource.Metadata.Name == "flightctl-api":
			apiDeployment = &appsv1.Deployment{}
			decodeKubernetesManifest(t, &doc, apiDeployment)
		}
	}

	require.NotEmpty(t, apiConfig)
	cfg, err := config.NewFromFile(writeHelmValues(t, apiConfig))
	require.NoError(t, err)
	if ref == nil && file == "" {
		require.Nil(t, cfg.RegistryCredentials)
	} else {
		require.NotNil(t, cfg.RegistryCredentials)
		require.True(t, cfg.RegistryCredentials.Seed.Enabled)
		require.Equal(t, ref, cfg.RegistryCredentials.Seed.Source.SecretRef)
		if file != "" {
			require.NotNil(t, cfg.RegistryCredentials.Seed.Source.AuthFile)
			require.Equal(t, file, *cfg.RegistryCredentials.Seed.Source.AuthFile)
		} else {
			require.Nil(t, cfg.RegistryCredentials.Seed.Source.AuthFile)
		}
	}

	require.NotNil(t, apiDeployment)
	pod := apiDeployment.Spec.Template.Spec
	require.Equal(t, "flightctl-api", pod.ServiceAccountName)
	require.Contains(t, pod.Volumes, corev1.Volume{
		Name:         "flightctl-api-config",
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "flightctl-api-config"}}},
	})
	var mounts []corev1.VolumeMount
	for _, container := range pod.Containers {
		if container.Name == "flightctl-api" {
			mounts = container.VolumeMounts
			break
		}
	}
	require.Contains(t, mounts, corev1.VolumeMount{Name: "flightctl-api-config", MountPath: "/root/.flightctl/config.yaml", SubPath: "config.yaml", ReadOnly: true})
	if ref == nil {
		require.Empty(t, roles)
		require.Empty(t, bindings)
		return
	}
	require.Len(t, roles, 1)
	require.Len(t, bindings, 1)
	require.Equal(t, ref.Namespace, roles[0].Namespace)
	require.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}, ResourceNames: []string{ref.Name}}}, roles[0].Rules)
	require.Equal(t, ref.Namespace, bindings[0].Namespace)
	require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roles[0].Name}, bindings[0].RoleRef)
	require.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: pod.ServiceAccountName, Namespace: apiDeployment.Namespace}}, bindings[0].Subjects)
}

func decodeKubernetesManifest(t *testing.T, node *yaml.Node, obj any) {
	t.Helper()
	raw, err := yaml.Marshal(node)
	require.NoError(t, err)
	require.NoError(t, k8syaml.Unmarshal(raw, obj))
}
