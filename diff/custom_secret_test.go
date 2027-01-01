package diff

import (
	"bytes"
	"testing"

	"github.com/mgutz/ansi"
	"github.com/stretchr/testify/require"

	"github.com/databus23/helm-diff/v3/manifest"
)

const (
	customSecretOld = `apiVersion: secretsmanager.aws.upbound.io/v1beta1
kind: Secret
metadata:
  name: db
spec:
  forProvider:
    region: eu-west-1
`
	customSecretNew = `apiVersion: secretsmanager.aws.upbound.io/v1beta1
kind: Secret
metadata:
  name: db
spec:
  forProvider:
    region: us-east-1
`
	coreSecret = `apiVersion: v1
kind: Secret
metadata:
  name: db
data:
  password: c3VwZXJzZWNyZXQ=
`
)

func secretIndex(key, content string) map[string]*manifest.MappingResult {
	return map[string]*manifest.MappingResult{key: {Name: key, Kind: "Secret", Content: content}}
}

// A custom resource whose kind is Secret is not a core Secret: it has a spec,
// whose changes have to be reported.
func TestManifestsCustomResourceOfKindSecret(t *testing.T) {
	ansi.DisableColors(true)
	const key = "default, db, Secret (secretsmanager.aws.upbound.io)"

	for name, options := range map[string]Options{
		"redacted": {},
		"decoded":  {ShowSecretsDecoded: true},
	} {
		t.Run(name, func(t *testing.T) {
			options.OutputFormat = "diff"
			options.OutputContext = -1

			var out bytes.Buffer
			require.True(t, Manifests(secretIndex(key, customSecretOld), secretIndex(key, customSecretNew), &options, &out))
			require.Contains(t, out.String(), "-     region: eu-west-1\n+     region: us-east-1\n")

			out.Reset()
			require.True(t, Manifests(nil, secretIndex(key, customSecretNew), &options, &out))
			require.Contains(t, out.String(), "+     region: us-east-1\n")

			out.Reset()
			require.True(t, Manifests(secretIndex(key, customSecretOld), nil, &options, &out))
			require.Contains(t, out.String(), "-     region: eu-west-1\n")
		})
	}
}

// A core Secret stays redacted when it is compared with a custom resource of
// the same kind, as when a chart moves from one to the other.
func TestManifestsCoreSecretComparedWithCustomResource(t *testing.T) {
	ansi.DisableColors(true)
	const (
		coreKey   = "default, db, Secret (v1)"
		customKey = "default, db, Secret (secretsmanager.aws.upbound.io)"
	)
	options := &Options{OutputFormat: "diff", OutputContext: -1, FindRenames: 1}

	var out bytes.Buffer
	require.True(t, Manifests(secretIndex(coreKey, coreSecret), secretIndex(customKey, customSecretNew), options, &out))
	require.Contains(t, out.String(), "-   password: '-------- # (11 bytes)'")
	require.Contains(t, out.String(), "+     region: us-east-1\n")
	require.NotContains(t, out.String(), "c3VwZXJzZWNyZXQ=")

	out.Reset()
	require.True(t, Manifests(secretIndex(customKey, customSecretNew), secretIndex(coreKey, coreSecret), options, &out))
	require.Contains(t, out.String(), "-     region: us-east-1\n")
	require.Contains(t, out.String(), "+   password: '++++++++ # (11 bytes)'")
	require.NotContains(t, out.String(), "c3VwZXJzZWNyZXQ=")

	// Decoding leaves the custom resource as it is too.
	options.ShowSecretsDecoded = true
	out.Reset()
	require.True(t, Manifests(secretIndex(coreKey, coreSecret), secretIndex(customKey, customSecretNew), options, &out))
	require.Contains(t, out.String(), "-   password: supersecret\n")
	require.Contains(t, out.String(), "+     region: us-east-1\n")

	out.Reset()
	require.True(t, Manifests(secretIndex(customKey, customSecretNew), secretIndex(coreKey, coreSecret), options, &out))
	require.Contains(t, out.String(), "-     region: us-east-1\n")
	require.Contains(t, out.String(), "+   password: supersecret\n")
}
