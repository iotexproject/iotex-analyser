package db

import (
	"errors"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type BaseModel struct {
	IndexName   string `gorm:"-"`
	IndexHeight uint64 `gorm:"-"`
}

type IndexHeight struct {
	ID     uint32 `gorm:"primary_key;auto_increment"`
	Name   string `gorm:"size:128;not null;unique"`
	Height uint64 `sql:"type:bigint"`
}

var indexCache sync.Map

// afterIndexRead, when set, runs in GetIndexHeight between the database read and
// the cache store. Tests use it to interleave a concurrent write.
var afterIndexRead func(name string)

// ClearIndexCache clears the in-memory index height cache, intended for testing only.
func ClearIndexCache() {
	indexCache.Range(func(k, _ any) bool {
		indexCache.Delete(k)
		return true
	})
}

// UpdateIndexHeightByTx writes name's height inside tx. It does not touch the cache:
// the transaction may still fail or roll back, and a cached height that was never
// committed made the runner skip blocks and let dependent plugins read past
// uncommitted data (#177). The runner publishes the committed height after the
// plugin's PutBlock / PutBlocks returns (PublishIndexHeight).
func UpdateIndexHeightByTx(tx *gorm.DB, name string, height uint64) error {
	return tx.Model(&IndexHeight{}).Where("name = ?", name).UpdateColumn("height", height).Error
}

// UpdateIndexHeight writes name's height outside a transaction and caches it first.
// Plugins call it after their data is already durable elsewhere (ClickHouse), so if
// this write fails the cached height still matches the data, and the runner keeps it
// (ReconcileIndexHeight never lowers the cache) rather than writing the data twice.
func UpdateIndexHeight(name string, height uint64) error {
	indexCache.Store(name, height)
	return db.Model(&IndexHeight{}).Where("name = ?", name).UpdateColumn("height", height).Error
}

func GetIndexHeight(name string) (uint64, error) {
	height, ok := indexCache.Load(name)
	if ok {
		return height.(uint64), nil
	}
	var m *IndexHeight
	idx, err := m.ByName(name)
	if err != nil {
		if err != gorm.ErrRecordNotFound {
			return 0, err
		}
		// another goroutine may create it at the same time
		return 0, db.Clauses(clause.OnConflict{DoNothing: true}).Create(&IndexHeight{Name: name}).Error
	}
	if afterIndexRead != nil {
		afterIndexRead(name)
	}
	// LoadOrStore, not Store: this value was read before any later write could
	// commit, so it must not overwrite a height the plugin's own runner cached
	// in the meantime.
	cached, _ := indexCache.LoadOrStore(name, idx.Height)
	return cached.(uint64), nil
}

// SetIndexHeight sets name's height to height, creating its row if there is none,
// and caches it. The runner uses it to start catch-up mode at a given height.
func SetIndexHeight(name string, height uint64) error {
	err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "name"}},
		DoUpdates: clause.Assignments(map[string]interface{}{"height": height}),
	}).Create(&IndexHeight{Name: name, Height: height}).Error
	if err != nil {
		return err
	}
	indexCache.Store(name, height)
	return nil
}

// PublishIndexHeight caches name's committed height. The runner calls it after the
// plugin's PutBlock / PutBlocks returned without error, so the write has committed
// and a plain read sees it.
func PublishIndexHeight(name string) (uint64, error) {
	height, err := GetCommittedIndexHeight(name)
	if err != nil {
		return 0, err
	}
	indexCache.Store(name, height)
	return height, nil
}

// ReconcileIndexHeight brings name's cached height up to the committed one after a
// failed or interrupted PutBlock / PutBlocks, and returns the cached height.
//
// The row is read with FOR UPDATE, which waits for a transaction that still holds it.
// After an ambiguous commit error (the connection dropped around COMMIT) that
// transaction may still be finishing on the server; once it has, the read returns what
// it committed, so a write that did commit is not done again. lock_timeout bounds the
// wait; on error the cache is left as it was and the caller retries later.
//
// The cache is only raised, never lowered: a cached height above the committed one
// comes from UpdateIndexHeight, whose data is already durable (see there).
func ReconcileIndexHeight(name string) (uint64, error) {
	committed, err := lockedCommittedIndexHeight(name)
	if err != nil {
		return 0, err
	}
	for {
		cur, loaded := indexCache.LoadOrStore(name, committed)
		if !loaded {
			return committed, nil
		}
		if cur.(uint64) >= committed {
			return cur.(uint64), nil
		}
		if indexCache.CompareAndSwap(name, cur, committed) {
			return committed, nil
		}
	}
}

// lockedCommittedIndexHeight returns name's committed height, creating its row at 0 if
// there is none. It reads the row with FOR UPDATE, so it waits for a transaction that
// still holds the row and returns what that transaction committed; lock_timeout bounds
// the wait.
func lockedCommittedIndexHeight(name string) (uint64, error) {
	var committed uint64
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '30s'").Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&IndexHeight{Name: name}).Error; err != nil {
			return err
		}
		var idx IndexHeight
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("name = ?", name).Take(&idx).Error; err != nil {
			return err
		}
		committed = idx.Height
		return nil
	})
	return committed, err
}

// GetCommittedIndexHeight reads name's index height from the database, skipping the
// cache. The cache can be ahead of the database for plugins that use UpdateIndexHeight.
// A plugin that must not read past name's committed data reads name's height here. Unlike GetIndexHeight it does not create a missing row, and
// reports 0 for it.
func GetCommittedIndexHeight(name string) (uint64, error) {
	var idx IndexHeight
	err := db.Model(&IndexHeight{}).Where("name = ?", name).Take(&idx).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return idx.Height, err
}

func (m *IndexHeight) ByName(name string) (*IndexHeight, error) {
	var err error
	err = db.Model(m).Where("name = ?", name).Take(&m).Error
	if err != nil {
		return nil, err
	}
	return m, err
}
