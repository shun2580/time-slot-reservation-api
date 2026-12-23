package repository_test

import (
	"os"
	"testing"

	"github.com/shun2580/time-slot-reservation-api/internal/repository/repotest"
)

// StartMySQL が使い回すコンテナを、試験の後に止める。
func TestMain(m *testing.M) {
	os.Exit(repotest.Main(m))
}
