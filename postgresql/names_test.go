package postgresql

import (
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/acctest"
	"github.com/lib/pq"
)

// testUniqueName returns name with a random suffix, e.g. "role_simple_k3x9qz".
//
// Acceptance tests run against a shared server and a test whose teardown is
// skipped (failure, interrupted run, dropped connection) leaves its objects
// behind. Cluster-wide objects (roles, databases, replication slots) and
// objects created in the postgres database get a unique name so such
// leftovers can't make later tests fail with "already exists".
func testUniqueName(name string) string {
	return name + "_" + acctest.RandString(6)
}

var testUniqueSeq atomic.Uint64

// testUniqueSuffix returns a numeric suffix for test object names: the time
// in nanoseconds followed by a sequence number. Tests run in parallel and may
// read the same clock value (on macOS it moves in microseconds); the sequence
// number tells them apart.
func testUniqueSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(testUniqueSeq.Add(1), 10)
}

// testDropExtensionsIfExist drops the extensions (CASCADE) from the postgres
// database if they exist. Extension names can't be made unique and the
// resource creates them with IF NOT EXISTS, so one left behind by an earlier
// run would be adopted as is (in another schema, say), and objects left behind
// that depend on it would make its destroy fail.
func testDropExtensionsIfExist(t *testing.T, names ...string) {
	t.Helper()
	config := getTestConfig(t)
	for _, name := range names {
		dbExecute(t, config.connStr("postgres"), fmt.Sprintf("DROP EXTENSION IF EXISTS %s CASCADE", pq.QuoteIdentifier(name)))
	}
}
