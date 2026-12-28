package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

const (
	BatchUpdateTypeUserQuota = iota
	BatchUpdateTypeTokenQuota
	BatchUpdateTypeUsedQuota
	BatchUpdateTypeChannelUsedQuota
	BatchUpdateTypeRequestCount
	BatchUpdateTypeCount // if you add a new type, you need to add a new map and a new lock
)

var (
	batchUpdateStores [BatchUpdateTypeCount]map[int]int
	batchUpdateLocks  [BatchUpdateTypeCount]sync.Mutex
	batchFlushMu      sync.Mutex
)

func RunBatchUpdater(ctx context.Context) {
	interval := time.Duration(max(1, common.BatchUpdateInterval)) * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
			if err := batchUpdate(); err != nil {
				common.SysError(err.Error())
			}
		}
	}
}

func addNewRecord(kind, id, value int) {
	batchUpdateLocks[kind].Lock()
	defer batchUpdateLocks[kind].Unlock()
	if batchUpdateStores[kind] == nil {
		batchUpdateStores[kind] = make(map[int]int)
	}
	batchUpdateStores[kind][id] += value
}

// Serialize the periodic and final drains. Producers can continue writing
// while the DB is busy. Only failed deltas are merged back for the next pass.
func batchUpdate() error {
	batchFlushMu.Lock()
	defer batchFlushMu.Unlock()
	var firstErr error
	failed := 0
	for kind := range batchUpdateStores {
		batchUpdateLocks[kind].Lock()
		store := batchUpdateStores[kind]
		batchUpdateStores[kind] = nil
		batchUpdateLocks[kind].Unlock()
		for id, value := range store {
			var err error
			switch kind {
			case BatchUpdateTypeUserQuota:
				err = increaseUserQuota(id, value)
			case BatchUpdateTypeTokenQuota:
				err = increaseTokenQuota(id, value)
			case BatchUpdateTypeUsedQuota:
				err = updateUserUsedQuota(id, value)
			case BatchUpdateTypeChannelUsedQuota:
				err = updateChannelUsedQuota(id, value)
			case BatchUpdateTypeRequestCount:
				err = updateUserRequestCount(id, value)
			}
			if err != nil {
				addNewRecord(kind, id, value)
				failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("type=%d id=%d: %w", kind, id, err)
				}
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d quota updates pending, first failure: %w", failed, firstErr)
	}
	return nil
}

func RecordExist(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

func shouldUpdateRedis(fromDB bool, err error) bool {
	return common.RedisEnabled && fromDB && err == nil
}
