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

// QuotaData 柱状图数据
type QuotaData struct {
	Id        int    `json:"id"`
	UserID    int    `json:"user_id" gorm:"index"`
	Username  string `json:"username" gorm:"index:idx_qdt_model_user_name,priority:2;size:64;default:''"`
	ModelName string `json:"model_name" gorm:"index:idx_qdt_model_user_name,priority:1;size:64;default:''"`
	CreatedAt int64  `json:"created_at" gorm:"bigint;index:idx_qdt_created_at,priority:2"`
	TokenUsed int    `json:"token_used" gorm:"default:0"`
	Count     int    `json:"count" gorm:"default:0"`
	Quota     int    `json:"quota" gorm:"default:0"`
}

func UpdateQuotaData(ctx context.Context) {
	for {
		if common.DataExportEnabled {
			if err := saveDashboardData(); err != nil {
				common.SysError(err.Error())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(max(1, common.DataExportInterval)) * time.Minute):
		}
	}
}

var CacheQuotaData = make(map[string]*QuotaData)
var CacheQuotaDataLock sync.Mutex
var dashboardFlushMu sync.Mutex

func mergeQuotaData(key string, data *QuotaData) {
	CacheQuotaDataLock.Lock()
	defer CacheQuotaDataLock.Unlock()
	if current := CacheQuotaData[key]; current != nil {
		current.Count += data.Count
		current.Quota += data.Quota
		current.TokenUsed += data.TokenUsed
		return
	}
	CacheQuotaData[key] = data
}

func LogQuotaData(userId int, username string, modelName string, quota int, createdAt int64, tokenUsed int) {
	createdAt -= createdAt % 3600
	key := fmt.Sprintf("%d-%s-%s-%d", userId, username, modelName, createdAt)
	mergeQuotaData(key, &QuotaData{
		UserID: userId, Username: username, ModelName: modelName, CreatedAt: createdAt,
		Count: 1, Quota: quota, TokenUsed: tokenUsed,
	})
}

// SaveQuotaDataCache is the shutdown barrier. Wallet and token updates are
// independent of dashboard export. A retry only processes outstanding records.
func SaveQuotaDataCache() error {
	return errors.Join(batchUpdate(), saveDashboardData())
}

func saveDashboardData() error {
	dashboardFlushMu.Lock()
	defer dashboardFlushMu.Unlock()
	CacheQuotaDataLock.Lock()
	pending := CacheQuotaData
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	var firstErr error
	for key, data := range pending {
		result := DB.Table("quota_data").Where("user_id = ? and username = ? and model_name = ? and created_at = ?",
			data.UserID, data.Username, data.ModelName, data.CreatedAt).Updates(map[string]any{
			"count":      gorm.Expr("count + ?", data.Count),
			"quota":      gorm.Expr("quota + ?", data.Quota),
			"token_used": gorm.Expr("token_used + ?", data.TokenUsed),
		})
		if result.Error == nil && result.RowsAffected == 0 {
			result = DB.Table("quota_data").Create(data)
		}
		if result.Error != nil {
			mergeQuotaData(key, data)
			if firstErr == nil {
				firstErr = fmt.Errorf("saving dashboard quota data: %w", result.Error)
			}
		}
	}
	return firstErr
}

func GetQuotaDataByUsername(username string, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").Where("username = ? and created_at >= ? and created_at <= ?", username, startTime, endTime).Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataByUserId(userId int, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").Where("user_id = ? and created_at >= ? and created_at <= ?", userId, startTime, endTime).Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataGroupByUser(startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	err = DB.Table("quota_data").
		Select("username, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used").
		Where("created_at >= ? and created_at <= ?", startTime, endTime).
		Group("username, created_at").
		Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetAllQuotaDates(startTime int64, endTime int64, username string) (quotaData []*QuotaData, err error) {
	if username != "" {
		return GetQuotaDataByUsername(username, startTime, endTime)
	}
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	// only select model_name, sum(count) as count, sum(quota) as quota, model_name, created_at from quota_data group by model_name, created_at;
	//err = DB.Table("quota_data").Where("created_at >= ? and created_at <= ?", startTime, endTime).Find(&quotaDatas).Error
	err = DB.Table("quota_data").Select("model_name, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, created_at").Where("created_at >= ? and created_at <= ?", startTime, endTime).Group("model_name, created_at").Find(&quotaDatas).Error
	return quotaDatas, err
}
