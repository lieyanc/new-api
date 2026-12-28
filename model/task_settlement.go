package model

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// CommitTaskSettlement makes the terminal status and quota changes durable
// together. A failed transaction leaves the task visible to the next poll.
// The status guard arbitrates between a realtime fetch and competing pollers.
func (t *Task) CommitTaskSettlement(from TaskStatus, reserved int, subscription bool) (bool, error) {
	if t.ID == 0 || !t.IsTerminal() ||
		from == TaskStatusSuccess || from == TaskStatusFailure || reserved < 0 || t.Quota < 0 {
		return false, errors.New("invalid task settlement transition")
	}
	delta := t.Quota - reserved
	var won bool
	var token Token
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		won, err = t.updateWithStatus(tx.Where("quota = ?", reserved), from)
		if err != nil || !won || delta == 0 {
			return err
		}

		// Bypass the periodic batch queue. Publishing a terminal status before
		// these deltas are on disk would make an interrupted charge unrecoverable.
		if subscription {
			if err := postConsumeUserSubscriptionDeltaTx(tx, t.PrivateData.SubscriptionId, int64(delta)); err != nil {
				return err
			}
		}
		userUpdates := map[string]any{"used_quota": gorm.Expr("used_quota + ?", delta)}
		if !subscription {
			userUpdates["quota"] = gorm.Expr("quota - ?", delta)
		}
		result := tx.Model(&User{}).Where("id = ?", t.UserId).Updates(userUpdates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("task settlement user %d missing", t.UserId)
		}
		if t.ChannelId > 0 {
			if err := tx.Model(&Channel{}).Where("id = ?", t.ChannelId).
				Update("used_quota", gorm.Expr("used_quota + ?", delta)).Error; err != nil {
				return err
			}
		}
		if t.PrivateData.TokenId > 0 {
			err := tx.Where("id = ? AND user_id = ?", t.PrivateData.TokenId, t.UserId).First(&token).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil // Deleting a token must not block the owner's refund.
			}
			if err != nil {
				return err
			}
			return increaseTokenQuotaTx(tx, token.Id, -delta)
		}
		return nil
	})
	if err != nil || !won {
		return false, err
	}
	if common.RedisEnabled && delta != 0 {
		if !subscription {
			if err := cacheIncrUserQuota(t.UserId, -int64(delta)); err != nil {
				common.SysLog("failed to sync task wallet quota: " + err.Error())
			}
		}
		if token.Key != "" {
			if err := cacheIncrTokenQuota(token.Key, -int64(delta)); err != nil {
				common.SysLog("failed to sync task token quota: " + err.Error())
			}
		}
	}
	return true, nil
}
