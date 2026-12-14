package db

import (
	"fmt"
	"os"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/iotexproject/iotex-analyser/internal/citest"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	// A runtime dir of its own: the default one is shared, and go test runs the
	// packages that use embedded postgres in parallel.
	runtime, err := os.MkdirTemp("", "embedded-postgres-")
	if err != nil {
		if citest.Required() {
			fmt.Printf("FATAL: cannot create the embedded postgres runtime dir: %v\n  CI requires the DB fixture.\n", err)
			return 1
		}
		fmt.Printf("WARNING: %v\n  DB tests will be skipped.\n", err)
		return m.Run()
	}
	defer os.RemoveAll(runtime)
	pg := embeddedpostgres.NewDatabase(
		embeddedpostgres.DefaultConfig().Port(9996).RuntimePath(runtime),
	)
	if err := pg.Start(); err != nil {
		if citest.Required() {
			fmt.Printf("FATAL: embedded postgres failed to start: %v\n  CI requires the DB fixture.\n", err)
			return 1
		}
		fmt.Printf("WARNING: embedded postgres failed to start: %v\n  DB tests will be skipped.\n", err)
		return m.Run()
	}
	defer pg.Stop()

	dsn := "host=localhost user=postgres password=postgres dbname=postgres port=9996 sslmode=disable"
	gormDB, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err == nil {
		err = gormDB.AutoMigrate(&IndexHeight{})
	}
	if err != nil {
		if citest.Required() {
			fmt.Printf("FATAL: embedded postgres not usable: %v\n  CI requires the DB fixture.\n", err)
			return 1
		}
		fmt.Printf("WARNING: embedded postgres not usable: %v\n  DB tests will be skipped.\n", err)
		return m.Run()
	}
	SetDB(gormDB)
	return m.Run()
}

// UpdateIndexHeightByTx leaves the cache alone; GetCommittedIndexHeight reads what is
// committed.
func TestGetCommittedIndexHeight(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	_, err := GetIndexHeight("v2") // creates the row at 0
	r.NoError(err)
	r.NoError(UpdateIndexHeight("v2", 99))

	tx := db.Begin()
	defer tx.Rollback() // a failed assertion must not leave the row locked
	r.NoError(UpdateIndexHeightByTx(tx, "v2", 100))
	cached, err := GetIndexHeight("v2")
	r.NoError(err)
	r.EqualValues(99, cached, "an open transaction does not move the cache")
	committed, err := GetCommittedIndexHeight("v2")
	r.NoError(err)
	r.EqualValues(99, committed)

	r.NoError(tx.Rollback().Error)
	cached, _ = GetIndexHeight("v2")
	r.EqualValues(99, cached, "nor does a rolled-back one")
	committed, err = GetCommittedIndexHeight("v2")
	r.NoError(err)
	r.EqualValues(99, committed)

	r.NoError(db.Transaction(func(tx *gorm.DB) error {
		return UpdateIndexHeightByTx(tx, "v2", 100)
	}))
	committed, err = GetCommittedIndexHeight("v2")
	r.NoError(err)
	r.EqualValues(100, committed)

	// unlike GetIndexHeight, a missing name is 0 and creates no row
	committed, err = GetCommittedIndexHeight("not-installed")
	r.NoError(err)
	r.Zero(committed)
	var n int64
	r.NoError(db.Model(&IndexHeight{}).Where("name = ?", "not-installed").Count(&n).Error)
	r.Zero(n)
}

// A failed write leaves the cache at the committed height, and a write that
// committed while reporting an error is picked up by ReconcileIndexHeight (#177).
func TestIndexHeightAfterFailedWrite(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	_, err := GetIndexHeight("p")
	r.NoError(err)
	r.NoError(UpdateIndexHeight("p", 41))

	err = db.Transaction(func(tx *gorm.DB) error {
		if err := UpdateIndexHeightByTx(tx, "p", 42); err != nil {
			return err
		}
		return fmt.Errorf("commit failed")
	})
	r.Error(err)
	cached, _ := GetIndexHeight("p")
	r.EqualValues(41, cached, "the runner retries block 42")
	h, err := ReconcileIndexHeight("p")
	r.NoError(err)
	r.EqualValues(41, h)

	// committed, but the caller saw an error: reconcile moves the cache up
	r.NoError(db.Transaction(func(tx *gorm.DB) error {
		return UpdateIndexHeightByTx(tx, "p", 42)
	}))
	cached, _ = GetIndexHeight("p")
	r.EqualValues(41, cached, "not cached until published")
	h, err = ReconcileIndexHeight("p")
	r.NoError(err)
	r.EqualValues(42, h)
	cached, _ = GetIndexHeight("p")
	r.EqualValues(42, cached)

	// a height cached by UpdateIndexHeight whose database write failed stays:
	// that plugin's data is already durable
	indexCache.Store("p", uint64(50))
	h, err = ReconcileIndexHeight("p")
	r.NoError(err)
	r.EqualValues(50, h)

	// a name with no row gets one at 0, like GetIndexHeight
	h, err = ReconcileIndexHeight("new")
	r.NoError(err)
	r.Zero(h)
	committed, err := GetCommittedIndexHeight("new")
	r.NoError(err)
	r.Zero(committed)
}

func TestPublishIndexHeight(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	_, err := GetIndexHeight("pub")
	r.NoError(err)
	r.NoError(db.Transaction(func(tx *gorm.DB) error {
		return UpdateIndexHeightByTx(tx, "pub", 7)
	}))
	h, err := PublishIndexHeight("pub")
	r.NoError(err)
	r.EqualValues(7, h)
	cached, _ := GetIndexHeight("pub")
	r.EqualValues(7, cached)

	// it stores what is committed, also when that is lower (catch-up rewinds)
	r.NoError(db.Transaction(func(tx *gorm.DB) error {
		return UpdateIndexHeightByTx(tx, "pub", 3)
	}))
	h, err = PublishIndexHeight("pub")
	r.NoError(err)
	r.EqualValues(3, h)
}

// ReconcileIndexHeight waits for a transaction that still holds the row, and returns
// what it committed rather than the older value.
func TestReconcileIndexHeightWaitsForInFlightCommit(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	_, err := GetIndexHeight("w")
	r.NoError(err)
	r.NoError(UpdateIndexHeight("w", 5))

	tx := db.Begin()
	defer tx.Rollback() // a failed assertion must not leave the row locked
	r.NoError(UpdateIndexHeightByTx(tx, "w", 6))
	done := make(chan uint64, 1)
	go func() {
		h, err := ReconcileIndexHeight("w")
		if err != nil {
			h = 999
		}
		done <- h
	}()
	select {
	case h := <-done:
		t.Fatalf("returned %d while the writer still held the row", h)
	case <-time.After(300 * time.Millisecond):
	}
	r.NoError(tx.Commit().Error)
	r.EqualValues(6, <-done)
}

// A reader that loaded the database value before a newer height was cached must
// not overwrite it with the older value.
func TestGetIndexHeightKeepsNewerCachedValue(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	_, err := GetIndexHeight("q")
	r.NoError(err)
	r.NoError(UpdateIndexHeight("q", 10))
	ClearIndexCache()

	// the reader reads 10 from the database; before it stores that, the runner
	// caches 11
	afterIndexRead = func(name string) { indexCache.Store(name, uint64(11)) }
	h, err := GetIndexHeight("q")
	afterIndexRead = nil
	r.NoError(err)
	r.EqualValues(11, h)
	cached, _ := indexCache.Load("q")
	r.EqualValues(11, cached, "the older database value must not replace it")

	// and through the public path: a miss stores, a hit never goes back
	ClearIndexCache()
	h, err = GetIndexHeight("q")
	r.NoError(err)
	r.EqualValues(10, h)
	indexCache.Store("q", uint64(12))
	h, err = GetIndexHeight("q")
	r.NoError(err)
	r.EqualValues(12, h)
}

// Catch-up mode on a fresh database: the plugin has no height row yet.
func TestSetIndexHeightCreatesRow(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()

	r.NoError(SetIndexHeight("fresh", 1000))
	committed, err := GetCommittedIndexHeight("fresh")
	r.NoError(err)
	r.EqualValues(1000, committed)
	h, err := ReconcileIndexHeight("fresh")
	r.NoError(err)
	r.EqualValues(1000, h, "the runner starts at 1001, not at block 1")

	// an existing row is moved, also backwards
	r.NoError(SetIndexHeight("fresh", 10))
	committed, err = GetCommittedIndexHeight("fresh")
	r.NoError(err)
	r.EqualValues(10, committed)
	cached, _ := GetIndexHeight("fresh")
	r.EqualValues(10, cached)
}

type autoMigrateProbe struct {
	ID uint64 `gorm:"primary_key"`
}

// AutoMigrate decides on the committed height: a stale cached 0 must not drop the
// tables of a plugin that has indexed data.
func TestAutoMigrateIgnoresStaleCache(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	r.NoError(db.Migrator().DropTable(&autoMigrateProbe{}))
	r.NoError(AutoMigrate("probe", &autoMigrateProbe{}))
	r.NoError(db.Create(&autoMigrateProbe{ID: 1}).Error)
	r.NoError(db.Transaction(func(tx *gorm.DB) error {
		return UpdateIndexHeightByTx(tx, "probe", 5)
	}))
	indexCache.Store("probe", uint64(0)) // committed but never published

	r.NoError(AutoMigrate("probe", &autoMigrateProbe{}))
	var n int64
	r.NoError(db.Model(&autoMigrateProbe{}).Count(&n).Error)
	r.EqualValues(1, n)
	r.NoError(db.Migrator().DropTable(&autoMigrateProbe{}))
}

// AutoMigrate waits for a transaction that is still writing the plugin's height, and
// then sees it committed instead of dropping the tables it wrote.
func TestAutoMigrateWaitsForInFlightHeight(t *testing.T) {
	if db == nil {
		t.Skip("embedded postgres not available")
	}
	r := require.New(t)
	r.NoError(db.Exec("TRUNCATE index_heights").Error)
	ClearIndexCache()
	r.NoError(db.Migrator().DropTable(&autoMigrateProbe{}))
	r.NoError(AutoMigrate("probe2", &autoMigrateProbe{}))

	tx := db.Begin()
	defer tx.Rollback()
	r.NoError(tx.Create(&autoMigrateProbe{ID: 1}).Error)
	r.NoError(UpdateIndexHeightByTx(tx, "probe2", 3))
	done := make(chan error, 1)
	go func() { done <- AutoMigrate("probe2", &autoMigrateProbe{}) }()
	select {
	case err := <-done:
		t.Fatalf("AutoMigrate returned (%v) while the height was still being written", err)
	case <-time.After(300 * time.Millisecond):
	}
	r.NoError(tx.Commit().Error)
	r.NoError(<-done)
	var n int64
	r.NoError(db.Model(&autoMigrateProbe{}).Count(&n).Error)
	r.EqualValues(1, n)
	r.NoError(db.Migrator().DropTable(&autoMigrateProbe{}))
}
