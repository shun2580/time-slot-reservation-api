package repotest

import (
	"os"
	"testing"
)

// StartMySQL が使い回すコンテナを、試験の後に止める。
func TestMain(m *testing.M) {
	os.Exit(Main(m))
}
