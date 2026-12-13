//go:build system
// +build system

// E17#4 回归测试（2026-12-13，三度实测后随修复落地）：TryClaim 的 AlreadyProcessing
// 有界等待 + 二次裁决。修复前行为：租约有效 → 立即让路 → handler 报错 → DLQ 适配器
// RecordTerminal 撞 PROCESSING 行 ErrConflict → 拒绝终态化 → pipeline commitable=false
// → 分区前沿钉死（组 Stable 不自愈）。三条用例分别钉住修复的三条出路：
//
//	① kill 孤儿（租约即将过期）→ 等待 → 内联 CAS 续占 → Claimed（本修复的主场景）
//	② 活持有者在等待期内结算  → 提前收场 → AlreadySettled（优雅交接，~2s 轮询即返）
//	③ 超长租约（> claimWaitMax）→ 不等待 → 立即让路 AlreadyProcessing（有界性守卫）
//
// 运行（同 opsprobe_system_test 的口径：env DSN 逃生舱 / testcontainers 回退）：
//	RELIABLE_MYSQL_DSN='test:test@tcp(127.0.0.1:3381)/reliable_test?charset=utf8mb4' \
//	RELIABLE_PG_DSN='postgres://test:test@127.0.0.1:5481/reliable_test?sslmode=disable' \
//	go test -tags system ./pkg/reliable/store/gormshared/ -run TestClaimWait -v
package gormshared_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ChenBigdata421/jxt-core/sdk/pkg/reliable"
	"github.com/ChenBigdata421/jxt-core/sdk/pkg/reliable/store/repotest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var waitDialects = []repotest.Dialect{repotest.DialectMySQL, repotest.DialectPostgres}

// seedClaimedRow 直插一行 PROCESSING（带 claim 三件套，满足 chk_processing_owner），
// lease_expires_at 由调用方指定——这是构造「kill 孤儿 / 活持有者」两种形态的唯一旋钮。
func seedClaimedRow(t *testing.T, db *gorm.DB, ev string, leaseExpires time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, db.Exec(
		`INSERT INTO event_consumption
		   (event_id,item_key,handler_id,tenant_id,event_type,aggregate_type,aggregate_id,causal_seq,topic,
		    status,attempt,replay_mode,claim_id,claimed_at,lease_expires_at,last_attempt_at,
		    first_seen_at,created_at,updated_at)
		 VALUES (?,'','wait-test.h',1,'FileUploaded','media','agg-1',NULL,'domain.media',
		    'PROCESSING',1,'AUTO','seed-claim',?,?,?, ?,?,?)`,
		ev, now, leaseExpires, now, now, now, now,
	).Error, "seed PROCESSING row must satisfy chk_processing_owner (claim_id/claimed_at/lease_expires_at all set)")
}

// claimInputFor 构造与种子行同一 key 的 ClaimInput。
func claimInputFor(ev string) reliable.ClaimInput {
	return reliable.ClaimInput{
		Key:      reliable.Key{EventID: ev, Handler: reliable.HandlerID("wait-test.h")},
		TenantID: 1,
		Meta:     reliable.Meta{EventType: "FileUploaded", AggregateType: "media", AggregateID: "agg-1"},
		Delivery: reliable.DeliveryMeta{Topic: "domain.media"},
	}
}

// TestClaimWait_KillOrphanReclaimed（E17#4 主场景回归）：持有者已死、租约 2s 后过期。
// 修复前：TryClaim 立即 AlreadyProcessing（→ 上层报错 → 分区钉死）。
// 修复后：等待 ~3s（2s 租约 + 1s 缓冲）→ 内联 CAS 续占 → Claimed，且行主已换。
func TestClaimWait_KillOrphanReclaimed(t *testing.T) {
	for _, d := range waitDialects {
		t.Run(string(d), func(t *testing.T) {
			db, cleanup := repotest.Setup(t, d)
			defer cleanup()
			st, _ := repotest.NewStoreFor(d, db)

			ev := "wait-kill-orphan-001"
			seedClaimedRow(t, db, ev, time.Now().UTC().Add(2*time.Second))

			start := time.Now()
			tok, dec, err := st.TryClaim(context.Background(), claimInputFor(ev), 30*time.Second)
			elapsed := time.Since(start)

			require.NoError(t, err)
			assert.Equal(t, reliable.Claimed, dec,
				"E17#4: expired-lease orphan must be inline-reclaimed after bounded wait, not AlreadyProcessing")
			assert.NotEmpty(t, tok, "reclaim must return our claim token")
			assert.GreaterOrEqual(t, elapsed, 2*time.Second, "must have waited for the lease to expire")
			assert.Less(t, elapsed, 10*time.Second, "bounded: wait ≈ lease+buffer, no runaway")

			var claimID string
			require.NoError(t, db.Raw(`SELECT claim_id FROM event_consumption WHERE event_id = ?`, ev).Scan(&claimID).Error)
			assert.Equal(t, string(tok), claimID, "row ownership must transfer to the reclaimer")
		})
	}
}

// TestClaimWait_LiveHolderSettlesDuringWait（优雅交接）：持有者活着，租约 8s，但 1.2s 后结算。
// 修复后：2s 轮询探测到 SUCCEEDED → 提前收场 AlreadySettled（不必等满 8s 租约）。
func TestClaimWait_LiveHolderSettlesDuringWait(t *testing.T) {
	for _, d := range waitDialects {
		t.Run(string(d), func(t *testing.T) {
			db, cleanup := repotest.Setup(t, d)
			defer cleanup()
			st, _ := repotest.NewStoreFor(d, db)

			ev := "wait-live-settle-001"
			seedClaimedRow(t, db, ev, time.Now().UTC().Add(8*time.Second))

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(1200 * time.Millisecond) // 持有者在等待期内结算
				_ = db.Exec(`UPDATE event_consumption SET status='SUCCEEDED', updated_at=? WHERE event_id=?`,
					time.Now().UTC(), ev).Error
			}()

			start := time.Now()
			_, dec, err := st.TryClaim(context.Background(), claimInputFor(ev), 30*time.Second)
			elapsed := time.Since(start)
			wg.Wait()

			require.NoError(t, err)
			assert.Equal(t, reliable.AlreadySettled, dec,
				"live holder settling during the wait must surface as AlreadySettled (graceful handoff)")
			assert.Less(t, elapsed, 6*time.Second,
				"early-exit poll (~2s cadence) must return well before the full 8s lease")
			assert.GreaterOrEqual(t, elapsed, time.Second, "settling at 1.2s cannot be observed before it happens")
		})
	}
}

// TestClaimWait_FarFutureLeaseYieldsImmediately（有界性守卫）：租约 120s（> claimWaitMax=45s）。
// 修复后仍须立即让路（不等待）——等待语义只为 LIVE 路径 30s 短租约的 kill 盲窗设计。
func TestClaimWait_FarFutureLeaseYieldsImmediately(t *testing.T) {
	for _, d := range waitDialects {
		t.Run(string(d), func(t *testing.T) {
			db, cleanup := repotest.Setup(t, d)
			defer cleanup()
			st, _ := repotest.NewStoreFor(d, db)

			ev := "wait-far-future-001"
			seedClaimedRow(t, db, ev, time.Now().UTC().Add(120*time.Second))

			start := time.Now()
			_, dec, err := st.TryClaim(context.Background(), claimInputFor(ev), 30*time.Second)
			elapsed := time.Since(start)

			require.NoError(t, err)
			assert.Equal(t, reliable.AlreadyProcessing, dec,
				"lease beyond claimWaitMax must yield immediately (bounded-wait guard)")
			assert.Less(t, elapsed, 2*time.Second, "no waiting for far-future leases")
		})
	}
}

// TestClaimWait_ContextCanceledDuringWait：等待期间 ctx 取消/超时必须透传 ctx.Err()，
// 不得伪装成 AlreadyProcessing（与 review #4 及 TryClaim dup-key 重试一致）。
func TestClaimWait_ContextCanceledDuringWait(t *testing.T) {
	for _, d := range waitDialects {
		t.Run(string(d), func(t *testing.T) {
			db, cleanup := repotest.Setup(t, d)
			defer cleanup()
			st, _ := repotest.NewStoreFor(d, db)

			ev := "wait-ctx-cancel-001"
			seedClaimedRow(t, db, ev, time.Now().UTC().Add(10*time.Second))

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			start := time.Now()
			_, dec, err := st.TryClaim(ctx, claimInputFor(ev), 30*time.Second)
			elapsed := time.Since(start)

			assert.ErrorIs(t, err, context.DeadlineExceeded, "ctx timeout during wait must return ctx.Err()")
			// Decision(0) 是零值断言（与 TryClaim dup-key ctx 分支的 return "", 0, ctx.Err()
			// 一致），非语义 Claimed——调用方契约是先查 err 再 switch decision，err≠nil 时
			// decision 无意义。勿误读成"Claimed 带错误"。
			assert.Equal(t, reliable.Decision(0), dec)
			assert.Less(t, elapsed, 2*time.Second, "must abort promptly when ctx is done")
		})
	}
}

// TestClaimWait_ThirdPartyReclaimExitsEarly：等待期间行被第三方续占（claim_id 变化），
// 轮询探测到后应提前退出并返回 AlreadyProcessing，而不必干等完原租约。
func TestClaimWait_ThirdPartyReclaimExitsEarly(t *testing.T) {
	for _, d := range waitDialects {
		t.Run(string(d), func(t *testing.T) {
			db, cleanup := repotest.Setup(t, d)
			defer cleanup()
			st, _ := repotest.NewStoreFor(d, db)

			ev := "wait-third-party-reclaim-001"
			seedClaimedRow(t, db, ev, time.Now().UTC().Add(15*time.Second))

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(500 * time.Millisecond)
				now := time.Now().UTC()
				_ = db.Exec(
					`UPDATE event_consumption SET claim_id=?, claimed_at=?, lease_expires_at=?, updated_at=? WHERE event_id=?`,
					"third-party-claim", now, now.Add(30*time.Second), now, ev,
				).Error
			}()

			start := time.Now()
			_, dec, err := st.TryClaim(context.Background(), claimInputFor(ev), 30*time.Second)
			elapsed := time.Since(start)
			wg.Wait()

			require.NoError(t, err)
			assert.Equal(t, reliable.AlreadyProcessing, dec,
				"third-party reclaim during wait must yield AlreadyProcessing without a second wait")
			assert.Less(t, elapsed, 6*time.Second,
				"must exit early on claim_id change instead of waiting the full 15s original lease")
		})
	}
}
