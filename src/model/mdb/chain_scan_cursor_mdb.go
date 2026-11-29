package mdb

import "time"

type ChainScanCursor struct {
	Network          string    `gorm:"column:network;primaryKey;size:32" json:"network"`
	LastScannedBlock uint64    `gorm:"column:last_scanned_block;not null" json:"last_scanned_block"`
	UpdatedAt        time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (c *ChainScanCursor) TableName() string {
	return "chain_scan_cursor"
}
