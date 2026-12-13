package gormshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ChenBigdata421/jxt-core/sdk/pkg/reliable"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// —— TryClaim（§3.1/§3.3：独立提交；D3 typed dup；D4 内联回收记 LEASE_ORPHAN）——

// E17#4 修复常量（2026-12-13，三度实测后落地）：AlreadyProcessing 有界等待的节奏与上限。
const (
	// claimWaitPollInterval：等待期间的轮询间隔——原持有者活着会在租约内结算（优雅停机
	// 场景），2s 一读让 AlreadySettled 在结算后 ~2s 即返回，而非干等满租约。读是按 uk 的
	// 点查，等待中的 key 数量 = 在途争议数（实测双流 70 量级），轮询负载可忽略。
	claimWaitPollInterval = 2 * time.Second
	// claimWaitBuffer：租约到期后再等的缓冲——覆盖 nowUTC() 与 DB 时钟的微小漂移及
	// 原持有者结算事务的提交延迟。
	claimWaitBuffer = 1 * time.Second
	// claimWaitMax：等待上限。LIVE 路径租约 TTL=30s（canaryLeaseTTL，两端一致），剩余
	// 租约 ≤ TTL；45s 覆盖 TTL+缓冲+读延迟。防御：若某调用方用了更长租约（剩余 >45s），
	// 不等待、按原行为让路——等待语义只为「kill 落 claim 窗」的短租约盲窗设计。
	claimWaitMax = 45 * time.Second
)

// TryClaim 对外入口：有界重试包装。
// A7（本轮评审）：原稿在 dup-key 后直接 `return s.TryClaim(...)` 递归调用自身且无深度上限。
// 病态并发（如另一路反复 insert-then-delete）下可栈溢出。改为有界循环（≤ 3 次），
// 超限返回 ErrConflict 交由上层上抛（不静默 ACK）。
func (s *GormStore) TryClaim(ctx context.Context, in reliable.ClaimInput, lease time.Duration) (reliable.ClaimToken, reliable.Decision, error) {
	const maxDupRetry = 3
	allowWait := true
	for i := 0; i < maxDupRetry; i++ {
		tok, dec, err, retry := s.tryClaimPass(ctx, in, lease, &allowWait)
		if !retry {
			return tok, dec, err
		}
		// review #14：dup-key 竞态重试前加 jitter 退避。热点 key 上 N 个消费者同时连试会把
		// uk_event_consumption 叶子上的 INSERT 争用放大 maxDupRetry 倍；退避把并发 claimant 错开。
		// 与 PR-7 的 single-RTT 优化正交——这里只是别让重试在争用最烈时硬撞。重试期间尊重 ctx 取消。
		delay := reliable.Backoff(i+1, 2*time.Millisecond, 50*time.Millisecond, s.jitter())
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, ctx.Err()
		case <-timer.C:
		}
	}
	return "", 0, fmt.Errorf("reliable: TryClaim exhausted %d dup-key retries for %s: %w", maxDupRetry, in.Key.EventID, reliable.ErrConflict)
}

// tryClaimPass 执行一轮占位。第四个返回值 retry=true 表示碰到 dup-key 竞态，应重读重试。
// allowWait（E17#4 修复）：租约仍有效时是否允许有界等待后二次裁决——外层 TryClaim 传 &allowWait
// （初始 true）；一旦进入等待即置 false，防止 waitAndReclaim 终裁撞 dup-key 返回外层循环后
// 叠加多轮等待；waitAndReclaim 的二次裁决传 nil（等待只做一层，有界）。
func (s *GormStore) tryClaimPass(ctx context.Context, in reliable.ClaimInput, lease time.Duration, allowWait *bool) (reliable.ClaimToken, reliable.Decision, error, bool) {
	if err := in.Key.Validate(); err != nil {
		return "", 0, err, false
	}
	claimID := uuid.NewString()
	now := nowUTC()
	expires := now.Add(lease)

	var existing EventConsumptionModel
	err := s.claimDB.WithContext(ctx).
		Where("event_id = ? AND handler_id = ? AND item_key = ?", in.Key.EventID, string(in.Key.Handler), in.Key.ItemKey).
		First(&existing).Error
	if err == nil {
		switch reliable.Status(existing.Status) {
		case reliable.StatusProcessing:
			if existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now) {
				if allowWait != nil && *allowWait {
					*allowWait = false
					// E17#4 修复（2026-12-13）：租约有效不再立即让路。三度实测（E3-mild 7 孤儿 /
					// E2-v2 双流 70 孤儿）证明：kill 落 claim 窗后，重投到达时旧租约仍有效 →
					// 立即让路 → handler 报错 → DLQ 适配器 RecordTerminal 撞 PROCESSING 行
					// ErrConflict → 拒绝终态化 → pipeline commitable=false → 分区前沿钉死
					// （组 Stable 不自愈，等下一次成员变化）。修复：有界等待至租约过期，再走
					// 下面的内联 CAS 续占（既有安全路径，零新增终态化语义）；等待期内原持有者
					// 若活着会结算 → 二次裁决收 AlreadySettled（优雅停机交接也由此受益）。
					return s.waitAndReclaim(ctx, in, lease, existing.ClaimID, existing.LeaseExpiresAt)
				}
				return "", reliable.AlreadyProcessing, nil, false // 二次裁决仍见有效租约：让路（有界，不再等待）
			}
			// 租约过期：内联 CAS 续占（D4：同时记 LEASE_ORPHAN）。
			// review #4：先查 res.Error——DB 错误/ctx 取消不得伪装成 AlreadyProcessing（否则调用方零感知）。
			// 边界注（E17#4 评审）：lease_expires_at <= ? 的 <= 刻意与上方门禁 !After(now)
			// 对齐（原 < 在"恰好等于"瞬间制造门禁说过期、CAS 拒收的 1ms 死区，RowsAffected=0
			// → AlreadyProcessing 假让路）。不是笔误，勿改回 <。
			res := s.claimDB.WithContext(ctx).Model(&EventConsumptionModel{}).
				Where("id = ? AND status = ? AND lease_expires_at <= ?", existing.ID, reliable.StatusProcessing, now).
				Updates(map[string]any{
					"status": reliable.StatusProcessing, "claim_id": claimID,
					"claimed_at": now, "lease_expires_at": expires, "last_attempt_at": now,
					"row_version": gorm.Expr("row_version + 1"),
				})
			if res.Error != nil {
				return "", 0, res.Error, false
			}
			if res.RowsAffected == 1 {
				// D4：内联回收也记 LEASE_ORPHAN，与 lease runner 观测一致。
				// D20（本轮）：这条内联 CAS 是【唯一】的重新占位路径——lease.Runner 只观测不改行。
				// claimID 传【被顶替掉的旧 claim_id】：幂等键按「哪一次占位成了孤儿」去重，
				// 与 ObserveExpiredLeases 记录同一孤儿时用的键一致，两条路径不会重复计数。
				_ = s.RecordAnomaly(ctx, s.claimDB, existing.TenantID, "LEASE_ORPHAN",
					reliable.Key{EventID: existing.EventID, Handler: reliable.HandlerID(existing.HandlerID), ItemKey: existing.ItemKey},
					existing.ClaimID, "lease expired; reclaimed inline by TryClaim")
				return reliable.ClaimToken(claimID), reliable.Claimed, nil, false
			}
			return "", reliable.AlreadyProcessing, nil, false
		default:
			// 终态或 RETRY_SCHEDULED：视为已结算（后者由 scheduler 经 ClaimForReplay 处理）。
			return "", reliable.AlreadySettled, nil, false
		}
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", 0, err, false
	}

	// 行不存在：INSERT 首次占位（claimDB 独立提交）。
	m := &EventConsumptionModel{
		EventID: in.Key.EventID, ItemKey: in.Key.ItemKey, HandlerID: string(in.Key.Handler),
		TenantID: in.TenantID, EventType: in.Meta.EventType, AggregateType: in.Meta.AggregateType,
		AggregateID: in.Meta.AggregateID, CausalSeq: in.Meta.CausalSeq, Topic: in.Delivery.Topic,
		Status: string(reliable.StatusProcessing), Attempt: 1,
		ClaimID: claimID, ClaimedAt: &now, LeaseExpiresAt: &expires, LastAttemptAt: &now,
		SrcPartition:    ptrInt32(in.Delivery.Partition),
		SrcOffset:       ptrInt64(in.Delivery.Offset),
		RawPayloadHash:  in.Delivery.PayloadHash,
		BrokerTimestamp: ptrTime(in.Delivery.BrokerTimestamp),
		RawKey:          append([]byte(nil), in.Delivery.RawKey...),
		Headers:         marshalHeaders(in.Delivery.Headers),
		FirstSeenAt: now, CreatedAt: now, UpdatedAt: now, ReplayMode: "AUTO",
	}
	if err := s.claimDB.WithContext(ctx).Create(m).Error; err != nil {
		// D3：dup 检测用 typed classifier.IsDuplicateKey，不字符串匹配。
		if s.classifier.IsDuplicateKey(err) {
			return "", 0, nil, true // A7：交由外层有界循环重读，不递归
		}
		return "", 0, err, false
	}
	return reliable.ClaimToken(claimID), reliable.Claimed, nil, false
}

// waitAndReclaim（E17#4 修复）：AlreadyProcessing 的有界等待 + 二次裁决。
//
// 语义：等待至（entry 时读到的）租约到期 + 缓冲，期间 2s 一轮探测「可提前收场」；
// 到点后调 tryClaimPass(allowWait=false) 做唯一一次二次裁决——复用既有分支：
//   - 原持有者活着、已在租约内结算          → AlreadySettled（优雅交接，~结算后 2s 内返回）
//   - 原持有者死了、租约已过期              → 内联 CAS 续占 → Claimed（D4 路径，记 LEASE_ORPHAN）
//   - 等待期被第三方续占（新有效租约）       → AlreadyProcessing 让路（有界：不二次等待）
//   - 行被删/终态                          → AlreadySettled / 走 INSERT（dup 由外层循环处理）
//
// 有界性三重保障：① 死线 = entry 租约 + 1s 缓冲（不追新租约延长）；② claimWaitMax=45s
// 硬上限（防超长租约的调用方意外等待）；③ ctx.Done 即退并返回 ctx.Err()（与 TryClaim
// dup-key 重试及 review #4 一致，不把取消/超时伪装成 AlreadyProcessing）。
// ③ 的上游后果链（推演留档）：LIVE handler 对 TryClaim 错误原样上抛 → pipeline
// commitEnvelopeFail → DLQ 适配器 Classify(context.Canceled)=Retryable → 拒绝终态化
// → 分区钉住——但 ctx 取消意味着 session 正在拆除（rebalance 进行中），钉住活不过
// 这次 rebalance：新 session 重投时租约早已过期，内联 CAS 续占直接接管。语义收敛。
//
// 不改任何结算/终态化规则：这是纯「等待后走既有路径」的仲裁者补位，详见
// jxt-benchmark/docs/核心资料/E17-4多分区钉死BUG详解_20261213.md §3（根因③）。
func (s *GormStore) waitAndReclaim(ctx context.Context, in reliable.ClaimInput, lease time.Duration, origClaimID string, expiresAt *time.Time) (reliable.ClaimToken, reliable.Decision, error, bool) {
	deadline := expiresAt.Add(claimWaitBuffer)
	wait := time.Until(deadline)
	if wait <= 0 || wait > claimWaitMax {
		// 已到期（读写间隙过期，罕见）→ 直接交二次裁决走 CAS；超长租约 → 不等待，现行让路语义。
		if wait <= 0 {
			return s.tryClaimPass(ctx, in, lease, nil)
		}
		return "", reliable.AlreadyProcessing, nil, false
	}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		poll := claimWaitPollInterval
		if remaining < poll {
			poll = remaining
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			// 与 TryClaim dup-key 重试及 review #4 一致：ctx 取消/超时不得伪装成 AlreadyProcessing。
			return "", 0, ctx.Err(), false
		case <-timer.C:
		}
		// 提前收场探测（点查）：行已结算/被第三方续占/被删 → 不必等满，立即交二次裁决。
		// 瞬时 DB 错不致命（下一轮再探或死线到点走终裁），但 ctx 已取消时立即透传 ctx.Err()。
		var probe EventConsumptionModel
		err := s.claimDB.WithContext(ctx).
			Where("event_id = ? AND handler_id = ? AND item_key = ?", in.Key.EventID, string(in.Key.Handler), in.Key.ItemKey).
			First(&probe).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			break // 行没了（保留清理竞态）→ 终裁走 INSERT
		}
		if err != nil {
			if ctx.Err() != nil {
				return "", 0, ctx.Err(), false
			}
			continue // 瞬时读失败：等下一轮（死线兜底）
		}
		if reliable.Status(probe.Status) != reliable.StatusProcessing {
			break // 已结算/RETRY_SCHEDULED → 终裁收 AlreadySettled
		}
		if probe.ClaimID != origClaimID {
			break // 已被第三方续占 → 不必等满，立即交二次裁决（收 AlreadyProcessing）
		}
		if probe.LeaseExpiresAt == nil || !probe.LeaseExpiresAt.Add(claimWaitBuffer).After(nowUTC()) {
			break // 租约到期且已过缓冲 → 终裁走内联 CAS
		}
	}
	return s.tryClaimPass(ctx, in, lease, nil)
}
