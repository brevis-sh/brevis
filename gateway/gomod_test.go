package gateway_test

import (
	"bufio"
	"bytes"
	"os"
	"strings"
	"testing"
)

// The library's go.mod never requires Iceberg.
//
// The Iceberg sink is a module of its own, gateway/sink/iceberg, because a
// build tag prunes what compiles and not what go.mod requires: one import of
// it from this module and every consumer who compiles their own gateway
// downloads, sums and pins iceberg-go, whether or not they write to a lake.
// Arrow is not on the list: the BigQuery sink already brings it.
func TestTheLibraryDoesNotRequireIceberg(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if got := icebergRequires(data); len(got) > 0 {
		t.Errorf("gateway/go.mod requires %s: import it from gateway/sink/iceberg, "+
			"which is a module of its own, and never from the library", strings.Join(got, ", "))
	}

	// The guard has to be able to fail.
	planted := append(data, []byte("\nrequire brevis.sh/brevis/sdk/iceberg v0.2.0\n")...)
	if got := icebergRequires(planted); len(got) != 1 {
		t.Errorf("a planted require of sdk/iceberg was not caught: %v", got)
	}
}

// icebergRequires is every module path in a go.mod that brings Iceberg.
func icebergRequires(gomod []byte) []string {
	var found []string
	sc := bufio.NewScanner(bytes.NewReader(gomod))
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sc.Text()), "require"))
		for _, module := range []string{"github.com/apache/iceberg-go", "brevis.sh/brevis/sdk/iceberg"} {
			if strings.HasPrefix(line, module+" ") || strings.HasPrefix(line, module+"/") {
				found = append(found, module)
			}
		}
	}
	return found
}
