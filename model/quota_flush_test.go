package model

import (
	"errors"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupQuotaBatch(t *testing.T) {
	t.Helper()
	truncateTables(t)
	oldBatch, oldExport := common.BatchUpdateEnabled, common.DataExportEnabled
	common.BatchUpdateEnabled, common.DataExportEnabled = true, false
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.DataExportEnabled = oldBatch, oldExport
		require.NoError(t, SaveQuotaDataCache())
	})
	require.NoError(t, DB.Create(&User{Id: 1, Username: "flush", Quota: 10000}).Error)
	require.NoError(t, DB.Create(&Token{Id: 1, UserId: 1, Key: "flush", RemainQuota: 10000}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 1, Name: "channel"}).Error)
}

func TestQuotaShutdownWithoutDashboard(t *testing.T) {
	setupQuotaBatch(t)
	require.NoError(t, DecreaseUserQuota(1, 1234, false))
	require.NoError(t, DecreaseTokenQuota(1, "flush", 1234))
	UpdateUserUsedQuotaAndRequestCount(1, 1234)
	UpdateChannelUsedQuota(1, 1234)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range cap(errs) {
		wg.Go(func() { errs <- SaveQuotaDataCache() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var u User
	var tok Token
	var ch Channel
	require.NoError(t, DB.First(&u, 1).Error)
	require.NoError(t, DB.First(&tok, 1).Error)
	require.NoError(t, DB.First(&ch, 1).Error)
	require.Equal(t, 8766, u.Quota)
	require.Equal(t, 8766, tok.RemainQuota)
	require.Equal(t, 1234, tok.UsedQuota)
	require.Equal(t, 1234, u.UsedQuota)
	require.Equal(t, 1, u.RequestCount)
	require.Equal(t, int64(1234), ch.UsedQuota)
}

func TestQuotaFlushRetriesOnlyFailedDeltas(t *testing.T) {
	setupQuotaBatch(t)
	require.NoError(t, DecreaseUserQuota(1, 125, false))
	require.NoError(t, DecreaseTokenQuota(1, "flush", 125))
	fail := true
	errWrite := errors.New("temporary write failure")
	const callback = "test:batch_write"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "users" {
			// Arrives after the batch snapshot and before the failed debit is requeued.
			addNewRecord(BatchUpdateTypeUserQuota, 1, 25)
			tx.AddError(errWrite)
		}
	}))
	t.Cleanup(func() { DB.Callback().Update().Remove(callback) })
	require.ErrorIs(t, SaveQuotaDataCache(), errWrite)
	fail = false
	require.NoError(t, SaveQuotaDataCache())
	require.NoError(t, SaveQuotaDataCache())
	var u User
	var tok Token
	require.NoError(t, DB.First(&u, 1).Error)
	require.NoError(t, DB.First(&tok, 1).Error)
	require.Equal(t, 9900, u.Quota)
	require.Equal(t, 9875, tok.RemainQuota)
}

func TestQuotaFlushConcurrentWriters(t *testing.T) {
	setupQuotaBatch(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				addNewRecord(BatchUpdateTypeUserQuota, 1, -1)
			}
		})
		wg.Go(func() {
			if err := batchUpdate(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.NoError(t, SaveQuotaDataCache())
	var u User
	require.NoError(t, DB.First(&u, 1).Error)
	require.Equal(t, 9600, u.Quota)
}

func TestDashboardFlushMergesFailedWrites(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&QuotaData{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM quota_data") })
	const callback = "test:dashboard_write"
	errWrite := errors.New("temporary dashboard failure")
	fail := true
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "quota_data" {
			tx.AddError(errWrite)
		}
	}))
	t.Cleanup(func() { DB.Callback().Update().Remove(callback) })
	LogQuotaData(1, "user", "model", 10, 7200, 7)
	require.ErrorIs(t, SaveQuotaDataCache(), errWrite)
	fail = false
	for range 2 {
		LogQuotaData(1, "user", "model", 15, 7201, 5)
		require.NoError(t, SaveQuotaDataCache())
	}
	var rows []QuotaData
	require.NoError(t, DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, 3, rows[0].Count)
	require.Equal(t, 40, rows[0].Quota)
	require.Equal(t, 17, rows[0].TokenUsed)
}
