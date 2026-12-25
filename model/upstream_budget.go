package model

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrUpstreamBudget = errors.New("upstream budget unavailable")

// Amounts are millionths of the policy currency, independent of wallet quota.
// Charged is allocated liability, NOT an independently observed invoice.
const MaxUpstreamBudgetMicros int64 = 9_000_000_000_000_000

const (
	UpstreamBudgetCurrencyUSD = "USD"
	UpstreamBudgetCurrencyCNY = "CNY"
)

// Rows from before currency support are USD; a nonempty currency is never
// inferred or converted. Leave the historical rows and magnitudes unchanged.
func upstreamBudgetCurrency(currency string) string {
	if currency == "" {
		return UpstreamBudgetCurrencyUSD
	}
	return currency
}

func upstreamBudgetCurrencyScope(query *gorm.DB, currency string) *gorm.DB {
	if currency == UpstreamBudgetCurrencyUSD {
		return query.Where("(currency = ? OR currency = '' OR currency IS NULL)", currency)
	}
	return query.Where("currency = ?", currency)
}

// A separate, opt-in policy, not an extension of the Chat pilot's permissions.
const ResponsesBudgetProvider = "openai_responses"

// Persist a distinct policy family for the CNY pilot so older binaries cannot
// authorize it under their USD-only Responses gate after a rollback.
const cnyResponsesBudgetProvider = "openai_responses_cny_pilot"

func (p UpstreamBudget) IsResponses() bool {
	return p.Provider == ResponsesBudgetProvider || p.Provider == cnyResponsesBudgetProvider
}

// AdditionalModelCeilings maps explicitly reviewed Responses models to the
// maximum supplier cost per attempt, in policy currency micro-units. The original model retains
// its original ceiling. The set is independent of supplier discovery.
type AdditionalModelCeilings map[string]int64

func (limits AdditionalModelCeilings) Value() (driver.Value, error) {
	if len(limits) == 0 {
		return nil, nil
	}
	raw, err := common.Marshal(limits)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

func (limits *AdditionalModelCeilings) Scan(value any) error {
	var raw []byte
	switch v := value.(type) {
	case nil:
		*limits = nil
		return nil
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return ErrUpstreamBudget
	}
	var decoded AdditionalModelCeilings
	if common.Unmarshal(raw, &decoded) != nil {
		return ErrUpstreamBudget
	}
	*limits = decoded
	return nil
}

// A supplier identifier must be a single literal, never a list, alias rule or wildcard.
var responsesModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func ValidResponsesModelID(name string) bool { return responsesModelID.MatchString(name) }

func (p UpstreamBudget) ResponsesCeiling(name string) (int64, bool) {
	if !p.IsResponses() || !ValidResponsesModelID(name) {
		return 0, false
	}
	switch {
	case p.Provider == ResponsesBudgetProvider && upstreamBudgetCurrency(p.Currency) == UpstreamBudgetCurrencyUSD:
	case p.Provider == cnyResponsesBudgetProvider && p.Currency == UpstreamBudgetCurrencyCNY:
		if name != p.Model || len(p.AdditionalModelCeilings) != 0 {
			return 0, false
		}
	default:
		return 0, false
	}
	amount, extra := p.AdditionalModelCeilings[name]
	if name == p.Model {
		if extra {
			return 0, false
		}
		amount = p.AttemptCeilingMicros
	}
	return amount, amount > 0 && amount <= p.LimitMicros && amount <= MaxUpstreamBudgetMicros
}

type UpstreamBudget struct {
	ChannelID             int    `gorm:"primaryKey;autoIncrement:false" json:"channel_id"`
	Provider              string `gorm:"size:32" json:"provider"`
	Currency              string `gorm:"size:3" json:"currency,omitempty"`
	Enabled               bool   `json:"enabled"`
	Revision              int64  `json:"revision"`
	LimitMicros           int64  `json:"limit_micros"`
	HeldMicros            int64  `json:"held_micros"`
	ChargedMicros         int64  `json:"allocated_liability_micros"`
	AttemptCeilingMicros  int64  `json:"attempt_ceiling_micros"`
	Model                 string `gorm:"size:128" json:"model"`
	MaxRequestBytes       int64  `json:"max_request_bytes"`
	MaxOutputTokens       int64  `json:"max_output_tokens"`
	ValidUntil            int64  `json:"valid_until"`
	CeilingConfirmed      bool   `json:"ceiling_confirmed"`
	CostBasisHash         string `gorm:"size:64" json:"cost_basis_hash"`
	ReconciliationFrozen  bool   `json:"reconciliation_frozen"`
	SingleAttemptConsumed bool   `json:"single_attempt_consumed,omitempty"`

	AdditionalModelCeilings AdditionalModelCeilings `gorm:"type:text" json:"additional_model_ceilings,omitempty"`
}

// CanFundResponse is a preflight check only. The reservation still has to
// atomically claim the exact model ceiling under the same policy revision.
func (p UpstreamBudget) CanFundResponse(name string) bool {
	amount, ok := p.ResponsesCeiling(name)
	return ok && p.Enabled && !p.SingleAttemptConsumed && p.CeilingConfirmed && len(p.CostBasisHash) == 64 && !p.ReconciliationFrozen &&
		p.ValidUntil > time.Now().Unix() && p.ValidRequestLimit() && p.MaxOutputTokens >= 1 && p.MaxOutputTokens <= 32768 &&
		p.LimitMicros <= MaxUpstreamBudgetMicros && p.ChargedMicros >= 0 && p.ChargedMicros <= p.LimitMicros &&
		p.HeldMicros >= 0 && p.HeldMicros <= p.LimitMicros-p.ChargedMicros-amount
}

// ValidRequestLimit checks both configured and persisted policies. Never
// raise a channel's confirmed byte allowance implicitly.
func (p UpstreamBudget) ValidRequestLimit() bool {
	ceiling := int64(1 << 20)
	if p.IsResponses() {
		ceiling = 2 << 20
	}
	return p.MaxRequestBytes >= 1 && p.MaxRequestBytes <= ceiling
}

type UpstreamCostReservation struct {
	ID             string `gorm:"primaryKey;size:64" json:"id"`
	ChannelID      int    `gorm:"index" json:"channel_id"`
	PolicyRevision int64  `json:"policy_revision"`
	Currency       string `gorm:"size:3" json:"currency,omitempty"`
	CeilingMicros  int64  `json:"ceiling_micros"`
	SettledMicros  int64  `json:"settled_micros"`
	State          string `gorm:"size:32;index" json:"state"`
	CreatedAt      int64  `json:"created_at"`
	EvidenceHash   string `gorm:"size:64" json:"evidence_hash,omitempty"`
	RequestID      string `gorm:"size:64;index" json:"request_id"`
}

// The discovery pass is read-only; the publication pass locks the policy
// until the channel and its routing abilities have been updated together.
func BudgetForModelPublication(tx *gorm.DB, channelID int) (UpstreamBudget, error) {
	query := DB
	if tx != nil {
		query = lockForUpdate(tx)
	}
	var budget UpstreamBudget
	err := query.First(&budget, "channel_id = ?", channelID).Error
	return budget, err
}

func ConfigureUpstreamBudget(ctx context.Context, db *gorm.DB, policy UpstreamBudget, expected int64) error {
	now := time.Now().Unix()
	currency := upstreamBudgetCurrency(policy.Currency)
	switch currency {
	case UpstreamBudgetCurrencyUSD:
		if policy.Provider == cnyResponsesBudgetProvider {
			return ErrUpstreamBudget
		}
	case UpstreamBudgetCurrencyCNY:
		if !policy.IsResponses() || len(policy.AdditionalModelCeilings) != 0 {
			return ErrUpstreamBudget
		}
		policy.Provider = cnyResponsesBudgetProvider
	default:
		return ErrUpstreamBudget
	}
	if len(policy.AdditionalModelCeilings) > 255 || (policy.IsResponses() && !ValidResponsesModelID(policy.Model)) {
		return ErrUpstreamBudget
	}
	for name := range policy.AdditionalModelCeilings {
		if _, ok := policy.ResponsesCeiling(name); !ok {
			return ErrUpstreamBudget
		}
	}
	if policy.Enabled && (!policy.CeilingConfirmed || len(policy.CostBasisHash) != 64) {
		return ErrUpstreamBudget
	}
	if policy.ChannelID <= 0 || expected < 0 || expected >= MaxUpstreamBudgetMicros || policy.LimitMicros < 0 || policy.LimitMicros > MaxUpstreamBudgetMicros || policy.AttemptCeilingMicros <= 0 || policy.AttemptCeilingMicros > policy.LimitMicros || policy.Model == "" || len(policy.Model) > 128 || !policy.ValidRequestLimit() || policy.MaxOutputTokens < 1 || policy.MaxOutputTokens > 32768 || policy.ValidUntil <= now || policy.ValidUntil > now+30*86400 {
		return ErrUpstreamBudget
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var channel Channel
		if lockForUpdate(tx).Select("id", "status", "type", "key", "credential_ref", "upstream_budget_enabled").Where("id = ? AND type IN ? AND credential_ref <> ?", policy.ChannelID, []int{constant.ChannelTypeOpenAI, constant.ChannelTypeAli}, "").First(&channel).Error != nil {
			return ErrUpstreamBudget
		}
		if channel.Type == constant.ChannelTypeAli && channel.Key != "" {
			return ErrUpstreamBudget
		}
		if channel.Type == constant.ChannelTypeAli && policy.Provider != "bailian" {
			return ErrUpstreamBudget
		}
		if channel.Type == constant.ChannelTypeOpenAI && policy.Provider != "" && policy.Provider != "openai" && !policy.IsResponses() {
			return ErrUpstreamBudget
		}
		if policy.IsResponses() && (channel.Key != "" || (expected == 0 && channel.Status != common.ChannelStatusManuallyDisabled)) {
			return ErrUpstreamBudget
		}
		// Initial activation requires maintenance. Operators must drain calls
		// admitted under the previous unprotected policy before enabling.
		if policy.Enabled && !channel.UpstreamBudgetEnabled && channel.Status == common.ChannelStatusEnabled {
			return ErrUpstreamBudget
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&UpstreamBudget{ChannelID: policy.ChannelID}).Error; err != nil {
			return ErrUpstreamBudget
		}
		query := tx.Model(&UpstreamBudget{}).Where("channel_id = ? AND revision = ? AND held_micros <= ? - charged_micros", policy.ChannelID, expected, policy.LimitMicros)
		// Never convert an existing pilot into a Responses channel or vice versa.
		if expected > 0 && policy.IsResponses() {
			query = query.Where("provider = ?", policy.Provider)
		} else {
			query = query.Where("(provider IS NULL OR provider NOT IN ?)", []string{ResponsesBudgetProvider, cnyResponsesBudgetProvider})
		}
		// Currency is fixed at enrollment. Revision zero is the new empty
		// row just created above, not a way to re-denominate an enrolled channel.
		if expected == 0 {
			query = query.Where("(currency = '' OR currency IS NULL)")
		} else {
			query = upstreamBudgetCurrencyScope(query, currency)
		}
		if policy.Enabled {
			query = query.Where("(reconciliation_frozen = ? OR reconciliation_frozen IS NULL) AND (single_attempt_consumed = ? OR single_attempt_consumed IS NULL)", false, false)
		}
		values := map[string]any{
			"provider": policy.Provider,
			"enabled":  policy.Enabled, "revision": expected + 1, "limit_micros": policy.LimitMicros,
			"attempt_ceiling_micros": policy.AttemptCeilingMicros, "model": policy.Model, "additional_model_ceilings": policy.AdditionalModelCeilings,
			"max_request_bytes": policy.MaxRequestBytes, "max_output_tokens": policy.MaxOutputTokens, "valid_until": policy.ValidUntil,
			"ceiling_confirmed": policy.CeilingConfirmed, "cost_basis_hash": policy.CostBasisHash,
		}
		if currency == UpstreamBudgetCurrencyCNY {
			values["currency"] = currency
		}
		result := query.Updates(values)
		if result.Error != nil || result.RowsAffected != 1 {
			return ErrUpstreamBudget
		}
		// Configuration enrolls the channel permanently in this pilot. Disabled
		// means frozen, never an opt-out; no exit API is offered. Preserve this
		// marker through restore and all future configuration changes.
		result = tx.Model(&Channel{}).Where("id = ? AND credential_ref <> ?", policy.ChannelID, "").Update("upstream_budget_enabled", true)
		if result.Error != nil {
			return ErrUpstreamBudget
		}
		return nil
	})
}

func ReserveUpstreamCost(ctx context.Context, db *gorm.DB, policy UpstreamBudget) (UpstreamCostReservation, error) {
	return ReserveUpstreamModelCost(ctx, db, policy, policy.Model)
}

// ReserveUpstreamModelCost keeps a single atomic spending counter per channel.
// The same policy revision fences all model ceilings, including revocations.
func ReserveUpstreamModelCost(ctx context.Context, db *gorm.DB, policy UpstreamBudget, name string) (UpstreamCostReservation, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return UpstreamCostReservation{}, ErrUpstreamBudget
	}
	amount := policy.AttemptCeilingMicros
	currency := upstreamBudgetCurrency(policy.Currency)
	if currency != UpstreamBudgetCurrencyUSD && (currency != UpstreamBudgetCurrencyCNY || !policy.IsResponses()) {
		return UpstreamCostReservation{}, ErrUpstreamBudget
	}
	if policy.IsResponses() {
		var ok bool
		amount, ok = policy.ResponsesCeiling(name)
		if !ok {
			return UpstreamCostReservation{}, ErrUpstreamBudget
		}
	} else if name != policy.Model {
		return UpstreamCostReservation{}, ErrUpstreamBudget
	}
	if amount <= 0 || amount > MaxUpstreamBudgetMicros {
		return UpstreamCostReservation{}, ErrUpstreamBudget
	}
	r := UpstreamCostReservation{ID: hex.EncodeToString(id[:]), ChannelID: policy.ChannelID, PolicyRevision: policy.Revision, Currency: policy.Currency, CeilingMicros: amount, State: "held", CreatedAt: time.Now().Unix()}
	r.RequestID, _ = ctx.Value(common.RequestIdKey).(string)
	if r.RequestID == "" || len(r.RequestID) > 64 {
		r.RequestID = common.NewRequestId()
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if policy.IsResponses() {
			var current UpstreamBudget
			if tx.First(&current, "channel_id = ? AND revision = ?", policy.ChannelID, policy.Revision).Error != nil {
				return ErrUpstreamBudget
			}
			if actual, ok := current.ResponsesCeiling(name); !ok || current.Model != policy.Model || actual != amount {
				return ErrUpstreamBudget
			}
		}
		query := tx.Model(&UpstreamBudget{}).Where("channel_id = ? AND enabled = ? AND (reconciliation_frozen = ? OR reconciliation_frozen IS NULL) AND revision = ? AND attempt_ceiling_micros = ? AND ceiling_confirmed = ? AND valid_until > ? AND held_micros <= limit_micros - charged_micros - ?", policy.ChannelID, true, false, policy.Revision, policy.AttemptCeilingMicros, true, time.Now().Unix(), amount)
		values := map[string]any{"held_micros": gorm.Expr("held_micros + ?", amount)}
		if currency == UpstreamBudgetCurrencyCNY {
			// The CNY pilot gets one attempt, even on an error or after
			// reconciliation brings its monetary exposure below the limit.
			query = query.Where("(single_attempt_consumed = ? OR single_attempt_consumed IS NULL)", false)
			values["single_attempt_consumed"], values["enabled"] = true, false
		}
		result := upstreamBudgetCurrencyScope(query, currency).Updates(values)
		if result.Error != nil || result.RowsAffected != 1 {
			return ErrUpstreamBudget
		}
		if err := tx.Create(&r).Error; err != nil {
			return ErrUpstreamBudget
		}
		return nil
	})
	if err != nil {
		return UpstreamCostReservation{}, ErrUpstreamBudget
	}
	return r, nil
}

// Charging never reduces total exposure. A crash or failed write keeps held
// liability durable. There is deliberately no TTL-based automatic release.
func ChargeUpstreamCeiling(ctx context.Context, db *gorm.DB, id string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var r UpstreamCostReservation
		if err := tx.First(&r, "id = ?", id).Error; err != nil {
			return ErrUpstreamBudget
		}
		if r.State != "held" {
			return nil
		}
		update := tx.Model(&UpstreamCostReservation{}).Where("id = ? AND state = ?", id, "held").Updates(map[string]any{"state": "ceiling_charged", "settled_micros": r.CeilingMicros})
		if update.Error != nil {
			return ErrUpstreamBudget
		}
		if update.RowsAffected == 0 {
			return nil
		}
		query := tx.Model(&UpstreamBudget{}).Where("channel_id = ? AND held_micros >= ? AND charged_micros <= ?", r.ChannelID, r.CeilingMicros, int64(math.MaxInt64)-r.CeilingMicros)
		update = upstreamBudgetCurrencyScope(query, upstreamBudgetCurrency(r.Currency)).Updates(map[string]any{"held_micros": gorm.Expr("held_micros - ?", r.CeilingMicros), "charged_micros": gorm.Expr("charged_micros + ?", r.CeilingMicros)})
		if update.Error != nil || update.RowsAffected != 1 {
			return ErrUpstreamBudget
		}
		return nil
	})
}

// ReconcileUpstreamCost is the legacy USD-only model entry. The HTTP API
// requires a structured final bill; the CNY pilot has no currency-less path.
func ReconcileUpstreamCost(ctx context.Context, db *gorm.DB, id string, actual int64, evidence string) error {
	return reconcileUpstreamCost(ctx, db, id, UpstreamBudgetCurrencyUSD, actual, evidence)
}

func reconcileUpstreamCost(ctx context.Context, db *gorm.DB, id, currency string, actual int64, evidence string) error {
	if actual < 0 || actual > MaxUpstreamBudgetMicros || len(evidence) < 8 || len(evidence) > 256 {
		return ErrUpstreamBudget
	}
	h := sha256.Sum256([]byte(evidence))
	hash := hex.EncodeToString(h[:])
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var r UpstreamCostReservation
		if err := tx.First(&r, "id = ?", id).Error; err != nil {
			return ErrUpstreamBudget
		}
		if upstreamBudgetCurrency(r.Currency) != currency {
			return ErrUpstreamBudget
		}
		if r.State == "reconciled" || r.State == "reconciled_over_ceiling" {
			if r.SettledMicros == actual && r.EvidenceHash == hash {
				return nil
			}
			return ErrUpstreamBudget
		}
		state := "reconciled"
		if actual > r.CeilingMicros {
			state = "reconciled_over_ceiling"
		}
		update := tx.Model(&UpstreamCostReservation{}).Where("id = ? AND state = ?", id, r.State).Updates(map[string]any{"state": state, "settled_micros": actual, "evidence_hash": hash})
		if update.Error != nil || update.RowsAffected != 1 {
			return ErrUpstreamBudget
		}
		values := map[string]any{}
		if actual > r.CeilingMicros {
			values["enabled"] = false
		} // channel marker remains true: frozen, NOT opted out
		if r.State == "held" {
			values["held_micros"] = gorm.Expr("held_micros - ?", r.CeilingMicros)
			values["charged_micros"] = gorm.Expr("charged_micros + ?", actual)
		} else if r.State == "ceiling_charged" {
			values["charged_micros"] = gorm.Expr("charged_micros - ?", r.CeilingMicros-actual)
		} else {
			return ErrUpstreamBudget
		}
		query := tx.Model(&UpstreamBudget{}).Where("channel_id = ? AND charged_micros <= ?", r.ChannelID, int64(math.MaxInt64)-actual)
		if r.State == "held" {
			query = query.Where("held_micros >= ?", r.CeilingMicros)
		} else {
			query = query.Where("charged_micros >= ?", r.CeilingMicros)
		}
		update = upstreamBudgetCurrencyScope(query, currency).Updates(values)
		if update.Error != nil || update.RowsAffected != 1 {
			return ErrUpstreamBudget
		}
		return nil
	})
}
