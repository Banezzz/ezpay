package data

import (
	"errors"
	"sync"
	"time"

	"github.com/Banezzz/ezpay/model/dao"
	"github.com/Banezzz/ezpay/model/mdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	chainCursorMu    sync.Mutex
	chainCursorDB    *gorm.DB
	chainCursorCache = map[string]uint64{}
)

func syncChainCursorCacheLocked() {
	if dao.RuntimeDB != chainCursorDB {
		chainCursorDB = dao.RuntimeDB
		chainCursorCache = map[string]uint64{}
	}
}

// GetChainLastScannedBlock returns the highest confirmed block height already
// scanned for network, checking the in-memory cache first and falling back to
// RuntimeDB across restarts.
func GetChainLastScannedBlock(network string) (uint64, bool) {
	key := mdb.NormalizeNetwork(network)
	if key == "" {
		return 0, false
	}

	chainCursorMu.Lock()
	syncChainCursorCacheLocked()
	if block, ok := chainCursorCache[key]; ok {
		chainCursorMu.Unlock()
		return block, true
	}
	db := dao.RuntimeDB
	chainCursorMu.Unlock()

	if db == nil {
		return 0, false
	}

	var row mdb.ChainScanCursor
	if err := db.Where("network = ?", key).Take(&row).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, false
		}
		return 0, false
	}

	chainCursorMu.Lock()
	if dao.RuntimeDB == db {
		if cur, ok := chainCursorCache[key]; !ok || row.LastScannedBlock > cur {
			chainCursorCache[key] = row.LastScannedBlock
		}
		block := chainCursorCache[key]
		chainCursorMu.Unlock()
		return block, true
	}
	chainCursorMu.Unlock()
	return row.LastScannedBlock, true
}

// SetChainLastScannedBlock advances the per-chain scanned block watermark in
// memory and persists it to RuntimeDB when available.
func SetChainLastScannedBlock(network string, block uint64) {
	key := mdb.NormalizeNetwork(network)
	if key == "" {
		return
	}

	chainCursorMu.Lock()
	syncChainCursorCacheLocked()
	if cur, ok := chainCursorCache[key]; ok && block <= cur {
		chainCursorMu.Unlock()
		return
	}
	chainCursorCache[key] = block
	db := dao.RuntimeDB
	chainCursorMu.Unlock()

	if db == nil {
		return
	}

	row := mdb.ChainScanCursor{
		Network:          key,
		LastScannedBlock: block,
		UpdatedAt:        time.Now(),
	}
	_ = db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "network"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_scanned_block", "updated_at"}),
	}).Create(&row).Error
}

// ClearChainCursorMemoryCacheForTest clears only the in-memory watermark cache
// while keeping RuntimeDB intact so tests can verify restart reload behavior.
func ClearChainCursorMemoryCacheForTest() {
	chainCursorMu.Lock()
	chainCursorCache = map[string]uint64{}
	chainCursorMu.Unlock()
}

// ResetChainScanCursorsForTest clears both the in-memory cache and RuntimeDB rows.
func ResetChainScanCursorsForTest() {
	chainCursorMu.Lock()
	chainCursorCache = map[string]uint64{}
	db := dao.RuntimeDB
	chainCursorMu.Unlock()
	if db != nil {
		_ = db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&mdb.ChainScanCursor{}).Error
	}
}
