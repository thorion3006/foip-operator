package v2

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// v1Names are the plural, singular and short names of the v1 CRDs
// (failoverips, failoverprobes). During a v1 -> v2 upgrade both sets of CRDs
// exist at once; a shared name keeps the v2 CRD from being Established, and
// GitOps tools that prune v1 only after v2 is healthy then deadlock.
var v1Names = []string{
	"failoverips", "failoverip", "foip", "foips",
	"failoverprobes", "failoverprobe", "fprobe", "fprobes",
}

func TestCRDNamesDoNotClashWithV1(t *testing.T) {
	files, err := filepath.Glob("../../config/crd/bases/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs found: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		n := crd.Spec.Names
		for _, name := range append([]string{n.Plural, n.Singular}, n.ShortNames...) {
			if slices.Contains(v1Names, name) {
				t.Errorf("%s: name %q is also used by a v1 CRD", crd.Name, name)
			}
		}
	}
}
