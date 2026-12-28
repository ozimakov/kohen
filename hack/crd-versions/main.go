// Command crd-versions adds v1beta1 to the generated ConfigSync CRD.
//
// v1beta1 is v1alpha1 under another name: the API server converts between them
// by changing apiVersion, so there is no conversion webhook, and one Go package
// is enough. The operator keeps using v1alpha1, because Helm does not update
// CRDs and a newer operator must work with the CRD of an older release. When the
// two versions need to differ, give v1beta1 its own package and delete this.
package main

import (
	"fmt"
	"os"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func main() {
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "crd-versions:", err)
		os.Exit(1)
	}
}

func run(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var crd map[string]any
	if err := yaml.Unmarshal(data, &crd); err != nil {
		return err
	}
	spec, _ := crd["spec"].(map[string]any)
	versions, _ := spec["versions"].([]any)
	if len(versions) != 1 {
		return fmt.Errorf("%s has %d versions, want only the generated one", path, len(versions))
	}
	alpha, _ := versions[0].(map[string]any)
	beta := map[string]any{}
	for k, v := range alpha {
		beta[k] = v
	}
	// Stored as v1alpha1, so that going back to Kohen 1.1 and its CRD works.
	beta["name"], beta["storage"] = "v1beta1", false
	spec["versions"] = []any{alpha, beta}

	out, err := yaml.Marshal(crd)
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(out, &apiextensionsv1.CustomResourceDefinition{}); err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte("---\n"), out...), 0o644) //nolint:gosec // a generated manifest
}
