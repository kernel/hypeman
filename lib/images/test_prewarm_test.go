package images

import (
	"os"
	"strings"
	"testing"
)

const (
	testPrewarmStrictEnv = "HYPEMAN_TEST_PREWARM_STRICT"
	testRegistryEnv      = "HYPEMAN_TEST_REGISTRY"
)

// testImageRef maps a docker.io image to the local registry mirror that
// cmd/test-prewarm fills, so tests don't pull from Docker Hub.
func testImageRef(t *testing.T, source string) string {
	t.Helper()

	registry := strings.TrimSpace(os.Getenv(testRegistryEnv))
	registry = strings.TrimPrefix(strings.TrimPrefix(registry, "http://"), "https://")
	if registry == "" {
		if isTestPrewarmStrict() {
			t.Fatalf("%s is required when %s is enabled", testRegistryEnv, testPrewarmStrictEnv)
		}
		return source
	}

	ref, err := ParseNormalizedRef(source)
	if err != nil {
		t.Fatalf("parse source image ref %q: %v", source, err)
	}
	repo, ok := strings.CutPrefix(ref.Repository(), "docker.io/")
	if !ok {
		return source
	}
	if ref.Digest() != "" {
		return registry + "/" + repo + "@" + ref.Digest()
	}
	return registry + "/" + repo + ":" + ref.Tag()
}

func isTestPrewarmStrict() bool {
	v := strings.TrimSpace(os.Getenv(testPrewarmStrictEnv))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}
