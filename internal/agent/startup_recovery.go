package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/SECWG/UIR-Agent/internal/state"
)

// finishIdentityUpdate 在平台确认前单独保存候选凭据。
// 显式恢复和自动重新接入均复用这份凭据，以处理平台已保存更新但回执丢失的情况。
func finishIdentityUpdate(ctx context.Context, client *http.Client, o Options, original state.Identity, saved *state.Identity, codeHash string, reenroll bool) (state.Identity, *state.Store, bool, error) {
	if o.JoinToken == "" {
		return original, nil, false, errors.New("identity update requires --join-token")
	}
	store, err := state.OpenStore(o.DataDir)
	if err != nil {
		return original, nil, false, fmt.Errorf("stop the existing Agent before updating its identity: %w", err)
	}
	keepStore := false
	defer func() {
		if !keepStore {
			store.Close()
		}
	}()
	pending := state.Identity{Server: original.Server, DeviceID: original.DeviceID, Reenrolling: reenroll}
	if saved != nil {
		pending = *saved
	} else {
		// 发送首次请求前先把原身份存入任务库，避免恢复中断时丢失原凭据。
		if err = store.SaveIdentity(original); err != nil {
			return original, nil, false, err
		}
		pending.Credential = state.NewSecret()
	}
	pending.Server, pending.RecoveryCodeHash = original.Server, codeHash
	pendingPath := filepath.Join(o.DataDir, "recovery.pending.json")
	if err = state.WriteIdentity(pendingPath, pending); err != nil {
		return original, nil, false, err
	}
	receipt, err := enrollIdentity(ctx, client, pending, o.JoinToken, !reenroll, o.instanceID)
	if err != nil {
		var failure *joinFailure
		var duplicate *alreadyOnline
		denied := errors.As(err, &duplicate) ||
			(errors.As(err, &failure) && (failure.code == "DEVICE_INSTALLATION_IN_USE" ||
				(failure.status >= 400 && failure.status < 500 && !retryableEnrollment(err))))
		// 只有首次请求明确被拒绝时才能丢弃候选凭据。临时占用或结果不明时留待重试。
		if saved == nil && denied {
			if removeErr := os.Remove(pendingPath); removeErr != nil {
				return original, nil, false, fmt.Errorf("discard unused pending identity: %w (join failed: %v)", removeErr, err)
			}
		}
		return original, nil, false, err
	}
	pending.DeviceID, pending.Joined, pending.Reenrolling = receipt.DeviceID, true, false
	if err = store.Joined(pending); err == nil {
		err = state.WriteIdentity(filepath.Join(o.DataDir, "identity.json"), pending)
	}
	if err == nil {
		err = os.Remove(pendingPath)
	}
	if err != nil {
		return original, nil, false, err
	}
	log.Printf("device %s identity acknowledged; original device history retained", pending.DeviceID)
	keepStore = true
	return pending, store, false, nil
}
