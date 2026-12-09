package store

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

var (
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("conflict")
	ErrInsufficientCredits = errors.New("insufficient credits")
	ErrBudgetExceeded      = errors.New("api key budget exceeded")
	ErrAmountMismatch      = errors.New("payment amount mismatch")
	ErrDeploymentLimit     = errors.New("deployment limit reached")
)

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Email        string    `json:"email,omitempty"`
	AuthProvider string    `json:"authProvider,omitempty"`
	Balance      int64     `json:"balance"`
	CreatedAt    time.Time `json:"createdAt"`
}

type APIKey struct {
	ID          string     `json:"id"`
	UserID      string     `json:"-"`
	Name        string     `json:"name"`
	KeyPrefix   string     `json:"keyPrefix"`
	KeyHash     string     `json:"-"`
	BudgetLimit int64      `json:"budgetLimit"`
	Spent       int64      `json:"spent"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

type Payment struct {
	ID              string     `json:"id"`
	UserID          string     `json:"-"`
	Provider        string     `json:"provider"`
	OrderID         string     `json:"orderId"`
	ProviderTxID    string     `json:"providerTxId,omitempty"`
	ProviderEventID *string    `json:"providerEventId,omitempty"`
	Amount          int64      `json:"amount"`
	Status          string     `json:"status"`
	PaymentURL      string     `json:"paymentUrl,omitempty"`
	QRString        string     `json:"qrString,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	CompletedAt     *time.Time `json:"completedAt,omitempty"`
}

type LedgerEntry struct {
	ID           string          `json:"id"`
	UserID       string          `json:"-"`
	Kind         string          `json:"kind"`
	Delta        int64           `json:"delta"`
	BalanceAfter int64           `json:"balanceAfter"`
	RefID        string          `json:"refId"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
}

type Deployment struct {
	ID            string          `json:"id"`
	UserID        string          `json:"-"`
	Name          string          `json:"name"`
	Template      string          `json:"template"`
	Runtime       string          `json:"runtime"`
	ContainerName string          `json:"containerName,omitempty"`
	Status        string          `json:"status"`
	SecurityScore int             `json:"securityScore"`
	Hardening     json.RawMessage `json:"hardening,omitempty"`
	CostCredits   int64           `json:"costCredits"`
	CreatedAt     time.Time       `json:"createdAt"`
	StoppedAt     *time.Time      `json:"stoppedAt,omitempty"`
}

type AIUsage struct {
	ID               string    `json:"id"`
	UserID           string    `json:"-"`
	APIKeyID         *string   `json:"apiKeyId,omitempty"`
	Model            string    `json:"model"`
	Upstream         string    `json:"upstream"`
	PromptTokens     int       `json:"promptTokens"`
	CompletionTokens int       `json:"completionTokens"`
	ReservedCredits  int64     `json:"reservedCredits"`
	SettledCredits   int64     `json:"settledCredits"`
	Status           string    `json:"status"`
	CreatedAt        time.Time `json:"createdAt"`
}

// Store encapsulates transactional PostgreSQL persistence.
type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}

func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, schemaSQL)
	return err
}

// ResetForTest truncates all tables cleanly between integration tests.
func (s *Store) ResetForTest(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `TRUNCATE TABLE ai_usage, deployments, ledger_entries, payments, api_keys, user_identities, sessions, users CASCADE`)
	return err
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func marshalMeta(v any) []byte {
	if v == nil {
		return []byte("{}")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func (s *Store) CreateUser(ctx context.Context, id, username, passwordHash string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (id, username, password_hash, email, auth_provider)
		VALUES ($1, $2, $3, '', 'local')
		RETURNING id, username, password_hash, email, auth_provider, balance, created_at
	`, id, username, passwordHash).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.AuthProvider, &u.Balance, &u.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return User{}, ErrConflict
		}
		return User{}, err
	}
	return u, nil
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		SELECT id, username, password_hash, email, auth_provider, balance, created_at
		FROM users WHERE username = $1
	`, username).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.AuthProvider, &u.Balance, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

func (s *Store) GetUserByID(ctx context.Context, userID string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		SELECT id, username, password_hash, email, auth_provider, balance, created_at
		FROM users WHERE id = $1
	`, userID).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.AuthProvider, &u.Balance, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// UpsertOAuthUser atomically finds or registers an OAuth account keyed by (provider, providerSub).
func (s *Store) UpsertOAuthUser(
	ctx context.Context,
	provider, providerSub, email, preferredName, newUserID, newIdentityID string,
	suffixGen func() string,
) (User, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return User{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existing User
	err = tx.QueryRow(ctx, `
		SELECT u.id, u.username, u.password_hash, u.email, u.auth_provider, u.balance, u.created_at
		FROM user_identities ui
		JOIN users u ON u.id = ui.user_id
		WHERE ui.provider = $1 AND ui.provider_sub = $2
	`, provider, providerSub).Scan(
		&existing.ID, &existing.Username, &existing.PasswordHash,
		&existing.Email, &existing.AuthProvider, &existing.Balance, &existing.CreatedAt,
	)
	if err == nil {
		if email != "" && existing.Email != email {
			_, _ = tx.Exec(ctx, `UPDATE users SET email = $1 WHERE id = $2`, email, existing.ID)
			_, _ = tx.Exec(ctx, `UPDATE user_identities SET email = $1 WHERE provider = $2 AND provider_sub = $3`, email, provider, providerSub)
			existing.Email = email
		}
		if err := tx.Commit(ctx); err != nil {
			return User{}, false, err
		}
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return User{}, false, err
	}

	baseSlug := sanitizeOAuthSlug(preferredName, email, suffixGen)
	var created User
	var inserted bool
	for attempt := 0; attempt < 8; attempt++ {
		candidate := baseSlug
		if attempt > 0 {
			sfx := suffixGen()
			if len(sfx) > 4 {
				sfx = sfx[:4]
			}
			maxBase := 24 - 1 - len(sfx)
			if maxBase < 1 {
				maxBase = 1
			}
			prefix := baseSlug
			if len(prefix) > maxBase {
				prefix = strings.TrimRight(prefix[:maxBase], "-")
			}
			if prefix == "" {
				prefix = "usr"
			}
			candidate = prefix + "-" + sfx
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO users (id, username, password_hash, email, auth_provider)
			VALUES ($1, $2, '!oauth-only!', $3, $4)
			ON CONFLICT (username) DO NOTHING
			RETURNING id, username, password_hash, email, auth_provider, balance, created_at
		`, newUserID, candidate, email, provider).Scan(
			&created.ID, &created.Username, &created.PasswordHash,
			&created.Email, &created.AuthProvider, &created.Balance, &created.CreatedAt,
		)
		if err == nil {
			inserted = true
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return User{}, false, err
		}
	}
	if !inserted {
		return User{}, false, errors.New("failed to allocate unique oauth username")
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_identities (id, user_id, provider, provider_sub, email)
		VALUES ($1, $2, $3, $4, $5)
	`, newIdentityID, created.ID, provider, providerSub, email); err != nil {
		return User{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return User{}, false, err
	}
	return created, true, nil
}

func sanitizeOAuthSlug(preferred, email string, suffixGen func() string) string {
	raw := preferred
	if raw == "" && email != "" {
		if before, _, ok := strings.Cut(email, "@"); ok {
			raw = before
		} else {
			raw = email
		}
	}
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(raw) {
		isLower := r >= 'a' && r <= 'z'
		isDigit := r >= '0' && r <= '9'
		if isLower || isDigit {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 24 {
		slug = strings.Trim(slug[:24], "-")
	}
	if len(slug) < 3 {
		sfx := suffixGen()
		if len(sfx) > 4 {
			sfx = sfx[:4]
		}
		if slug == "" {
			slug = "user-" + sfx
		} else {
			slug = slug + "-" + sfx
		}
	}
	if len(slug) > 24 {
		slug = strings.TrimRight(slug[:24], "-")
	}
	return slug
}

func (s *Store) CreateAPIKey(ctx context.Context, key APIKey) (APIKey, error) {
	var out APIKey
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_keys (id, user_id, name, key_prefix, key_hash, budget_limit)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, user_id, name, key_prefix, key_hash, budget_limit, spent, revoked_at, created_at
	`, key.ID, key.UserID, key.Name, key.KeyPrefix, key.KeyHash, key.BudgetLimit).Scan(
		&out.ID, &out.UserID, &out.Name, &out.KeyPrefix, &out.KeyHash,
		&out.BudgetLimit, &out.Spent, &out.RevokedAt, &out.CreatedAt,
	)
	return out, err
}

func (s *Store) ListAPIKeys(ctx context.Context, userID string) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, name, key_prefix, budget_limit, spent, revoked_at, created_at
		FROM api_keys
		WHERE user_id = $1
		ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	keys := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &k.BudgetLimit, &k.Spent, &k.RevokedAt, &k.CreatedAt); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (s *Store) RevokeAPIKey(ctx context.Context, userID, keyID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE api_keys
		SET revoked_at = COALESCE(revoked_at, NOW())
		WHERE id = $1 AND user_id = $2
	`, keyID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) AuthenticateAPIKey(ctx context.Context, keyHash string) (User, APIKey, error) {
	var u User
	var k APIKey
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, u.username, u.password_hash, u.email, u.auth_provider, u.balance, u.created_at,
		       k.id, k.user_id, k.name, k.key_prefix, k.key_hash, k.budget_limit, k.spent, k.revoked_at, k.created_at
		FROM api_keys k
		JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL
	`, keyHash).Scan(
		&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.AuthProvider, &u.Balance, &u.CreatedAt,
		&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &k.KeyHash, &k.BudgetLimit, &k.Spent, &k.RevokedAt, &k.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, APIKey{}, ErrNotFound
	}
	return u, k, err
}

func (s *Store) CreatePayment(ctx context.Context, p Payment) (Payment, error) {
	var out Payment
	err := s.pool.QueryRow(ctx, `
		INSERT INTO payments (id, user_id, provider, order_id, provider_tx_id, amount, status, payment_url, qr_string)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, user_id, provider, order_id, provider_tx_id, provider_event_id, amount, status, payment_url, qr_string, created_at, completed_at
	`, p.ID, p.UserID, p.Provider, p.OrderID, p.ProviderTxID, p.Amount, p.Status, p.PaymentURL, p.QRString).Scan(
		&out.ID, &out.UserID, &out.Provider, &out.OrderID, &out.ProviderTxID,
		&out.ProviderEventID, &out.Amount, &out.Status, &out.PaymentURL, &out.QRString,
		&out.CreatedAt, &out.CompletedAt,
	)
	return out, err
}

func (s *Store) GetPaymentForUser(ctx context.Context, userID, orderID string) (Payment, error) {
	var p Payment
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, provider, order_id, provider_tx_id, provider_event_id, amount, status, payment_url, qr_string, created_at, completed_at
		FROM payments
		WHERE user_id = $1 AND order_id = $2
	`, userID, orderID).Scan(
		&p.ID, &p.UserID, &p.Provider, &p.OrderID, &p.ProviderTxID,
		&p.ProviderEventID, &p.Amount, &p.Status, &p.PaymentURL, &p.QRString,
		&p.CreatedAt, &p.CompletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrNotFound
	}
	return p, err
}

// ApplyPaymentWebhook atomically marks a pending payment completed and credits the user's balance once.
// Duplicate deliveries for the same order_id or (provider, provider_event_id) are safe idempotent no-ops.
func (s *Store) ApplyPaymentWebhook(ctx context.Context, ledgerID, provider, orderID, providerEventID, providerTxID string, amount int64, meta any) (bool, int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback(ctx)

	var pID, userID, status string
	var pAmount, curBalance int64
	err = tx.QueryRow(ctx, `
		SELECT p.id, p.user_id, p.amount, p.status, u.balance
		FROM payments p
		JOIN users u ON u.id = p.user_id
		WHERE p.order_id = $1 AND p.provider = $2
		FOR UPDATE OF p
	`, orderID, provider).Scan(&pID, &userID, &pAmount, &status, &curBalance)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, ErrNotFound
	}
	if err != nil {
		return false, 0, err
	}
	if amount <= 0 || amount != pAmount {
		return false, curBalance, ErrAmountMismatch
	}
	if status == "completed" {
		if err := tx.Commit(ctx); err != nil {
			return false, 0, err
		}
		return false, curBalance, nil
	}

	var eventIDArg *string
	if providerEventID != "" {
		eventIDArg = &providerEventID
	}

	tag, err := tx.Exec(ctx, `
		UPDATE payments
		SET status = 'completed',
		    provider_event_id = $1,
		    provider_tx_id = COALESCE(NULLIF($2, ''), provider_tx_id),
		    completed_at = NOW()
		WHERE id = $3 AND status = 'pending'
	`, eventIDArg, providerTxID, pID)
	if err != nil {
		if isUniqueViolation(err) {
			_ = tx.Rollback(ctx)
			u, uErr := s.GetUserByID(ctx, userID)
			if uErr != nil {
				return false, 0, uErr
			}
			return false, u.Balance, nil
		}
		return false, 0, err
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return false, 0, err
		}
		return false, curBalance, nil
	}

	var newBalance int64
	if err := tx.QueryRow(ctx, `
		UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
	`, pAmount, userID).Scan(&newBalance); err != nil {
		return false, 0, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, 'topup', $3, $4, $5, $6)
	`, ledgerID, userID, pAmount, newBalance, orderID, marshalMeta(meta)); err != nil {
		return false, 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return false, 0, err
	}
	return true, newBalance, nil
}

// GrantStarterCredits idempotently credits a one-time starter grant per user.
// It returns the resulting balance and whether this call inserted the grant.
func (s *Store) GrantStarterCredits(ctx context.Context, ledgerID, userID string, amount int64) (int64, bool, error) {
	if amount <= 0 {
		var bal int64
		err := s.pool.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1`, userID).Scan(&bal)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		return bal, false, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)

	var bal int64
	err = tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&bal)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, err
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, 'starter_grant', $3, $4, $2, $5)
		ON CONFLICT (ref_id) WHERE kind = 'starter_grant' DO NOTHING
	`, ledgerID, userID, amount, bal+amount, marshalMeta(map[string]any{"source": "starter_credits"}))
	if err != nil {
		return 0, false, err
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, false, err
		}
		return bal, false, nil
	}
	if err := tx.QueryRow(ctx, `
		UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
	`, amount, userID).Scan(&bal); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return bal, true, nil
}

// ReserveCredits atomically debits credits (and optional API key spend limit) and appends a ledger entry.
func (s *Store) ReserveCredits(ctx context.Context, ledgerID, userID, apiKeyID string, amount int64, kind, refID string, meta any) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var newBalance int64
	err = tx.QueryRow(ctx, `
		UPDATE users
		SET balance = balance - $1
		WHERE id = $2 AND balance >= $1
		RETURNING balance
	`, amount, userID).Scan(&newBalance)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrInsufficientCredits
	}
	if err != nil {
		return 0, err
	}

	if apiKeyID != "" {
		tag, err := tx.Exec(ctx, `
			UPDATE api_keys
			SET spent = spent + $1
			WHERE id = $2 AND user_id = $3 AND revoked_at IS NULL
			  AND (budget_limit = 0 OR spent + $1 <= budget_limit)
		`, amount, apiKeyID, userID)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() == 0 {
			return 0, ErrBudgetExceeded
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, ledgerID, userID, kind, -amount, newBalance, refID, marshalMeta(meta)); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newBalance, nil
}

// RefundCredits atomically credits back previously reserved/debited credits and records a refund ledger entry.
func (s *Store) RefundCredits(ctx context.Context, ledgerID, userID, apiKeyID string, amount int64, kind, refID string, meta any) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var newBalance int64
	if err := tx.QueryRow(ctx, `
		UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
	`, amount, userID).Scan(&newBalance); err != nil {
		return 0, err
	}

	if apiKeyID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE api_keys SET spent = GREATEST(0, spent - $1) WHERE id = $2 AND user_id = $3
		`, amount, apiKeyID, userID); err != nil {
			return 0, err
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, ledgerID, userID, kind, amount, newBalance, refID, marshalMeta(meta)); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newBalance, nil
}

// ReserveAIUsage atomically debits credits, checks API key budget, writes ledger 'ai_reserve', and creates ai_usage row.
func (s *Store) ReserveAIUsage(ctx context.Context, usageID, ledgerID, userID, apiKeyID, model, upstream string, reserved int64) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var newBalance int64
	err = tx.QueryRow(ctx, `
		UPDATE users SET balance = balance - $1 WHERE id = $2 AND balance >= $1 RETURNING balance
	`, reserved, userID).Scan(&newBalance)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrInsufficientCredits
	}
	if err != nil {
		return 0, err
	}

	var keyArg *string
	if apiKeyID != "" {
		tag, err := tx.Exec(ctx, `
			UPDATE api_keys
			SET spent = spent + $1
			WHERE id = $2 AND user_id = $3 AND revoked_at IS NULL
			  AND (budget_limit = 0 OR spent + $1 <= budget_limit)
		`, reserved, apiKeyID, userID)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() == 0 {
			return 0, ErrBudgetExceeded
		}
		keyArg = &apiKeyID
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ai_usage (id, user_id, api_key_id, model, upstream, reserved_credits, settled_credits, status)
		VALUES ($1, $2, $3, $4, $5, $6, 0, 'reserved')
	`, usageID, userID, keyArg, model, upstream, reserved); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, 'ai_reserve', $3, $4, $5, $6)
	`, ledgerID, userID, -reserved, newBalance, usageID, marshalMeta(map[string]any{"model": model, "upstream": upstream})); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newBalance, nil
}

// SettleAIUsage finalizes an AI call and refunds any unused reserved difference atomically.
func (s *Store) SettleAIUsage(ctx context.Context, usageID, refundLedgerID, userID, apiKeyID string, reserved, actual int64, promptTokens, completionTokens int) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	if actual < 0 {
		actual = 0
	}
	if actual > reserved {
		actual = reserved
	}

	// Claim reserved row first so duplicate settle calls cannot refund twice.
	tag, err := tx.Exec(ctx, `
		UPDATE ai_usage
		SET status = 'settled',
		    settled_credits = $1,
		    prompt_tokens = $2,
		    completion_tokens = $3
		WHERE id = $4 AND user_id = $5 AND status = 'reserved'
	`, actual, promptTokens, completionTokens, usageID, userID)
	if err != nil {
		return 0, err
	}

	var bal int64
	if tag.RowsAffected() == 0 {
		if err := tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1`, userID).Scan(&bal); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return bal, nil
	}

	diff := reserved - actual
	if diff > 0 {
		if err := tx.QueryRow(ctx, `
			UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
		`, diff, userID).Scan(&bal); err != nil {
			return 0, err
		}
		if apiKeyID != "" {
			if _, err := tx.Exec(ctx, `
				UPDATE api_keys SET spent = GREATEST(0, spent - $1) WHERE id = $2 AND user_id = $3
			`, diff, apiKeyID, userID); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
			VALUES ($1, $2, 'ai_settle_refund', $3, $4, $5, $6)
		`, refundLedgerID, userID, diff, bal, usageID, marshalMeta(map[string]any{"reserved": reserved, "actual": actual})); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1`, userID).Scan(&bal); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return bal, nil
}

// RefundAIUsage atomically refunds full reserved credits on upstream failure and marks usage refunded.
func (s *Store) RefundAIUsage(ctx context.Context, usageID, refundLedgerID, userID, apiKeyID string, reserved int64, reason string) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	// Claim reserved row first so duplicate refund calls cannot credit balance twice.
	tag, err := tx.Exec(ctx, `
		UPDATE ai_usage SET status = 'refunded', settled_credits = 0 WHERE id = $1 AND user_id = $2 AND status = 'reserved'
	`, usageID, userID)
	if err != nil {
		return 0, err
	}

	var newBalance int64
	if tag.RowsAffected() == 0 {
		if err := tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1`, userID).Scan(&newBalance); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return newBalance, nil
	}

	if err := tx.QueryRow(ctx, `
		UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
	`, reserved, userID).Scan(&newBalance); err != nil {
		return 0, err
	}

	if apiKeyID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE api_keys SET spent = GREATEST(0, spent - $1) WHERE id = $2 AND user_id = $3
		`, reserved, apiKeyID, userID); err != nil {
			return 0, err
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
		VALUES ($1, $2, 'ai_refund', $3, $4, $5, $6)
	`, refundLedgerID, userID, reserved, newBalance, usageID, marshalMeta(map[string]any{"reason": reason})); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newBalance, nil
}

// SweepStaleReservedAIUsage refunds ai_usage rows stuck in 'reserved' (e.g. after a crash mid-call).
// RefundAIUsage claims each row, so concurrent sweeps or late settles cannot double-credit.
func (s *Store) SweepStaleReservedAIUsage(ctx context.Context, olderThan time.Duration) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, COALESCE(api_key_id, ''), reserved_credits
		FROM ai_usage
		WHERE status = 'reserved' AND created_at < NOW() - make_interval(secs => $1)
		ORDER BY created_at
		LIMIT 100
	`, olderThan.Seconds())
	if err != nil {
		return 0, err
	}
	type staleUsage struct {
		id, userID, apiKeyID string
		reserved             int64
	}
	var stale []staleUsage
	for rows.Next() {
		var u staleUsage
		if err := rows.Scan(&u.id, &u.userID, &u.apiKeyID, &u.reserved); err != nil {
			rows.Close()
			return 0, err
		}
		stale = append(stale, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	swept := 0
	for _, u := range stale {
		if _, err := s.RefundAIUsage(ctx, u.id, newLedgerID(), u.userID, u.apiKeyID, u.reserved, "stale_reservation"); err != nil {
			return swept, err
		}
		swept++
	}
	return swept, nil
}

func newLedgerID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "ldg_" + hex.EncodeToString(b)
}

// CreateDeploymentAtomically enforces max 3 active pods per user, debits cost, and persists initial row.
func (s *Store) CreateDeploymentAtomically(ctx context.Context, dep Deployment, ledgerID string, maxActive int) (Deployment, int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Deployment{}, 0, err
	}
	defer tx.Rollback(ctx)

	var balance int64
	if err := tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1 FOR UPDATE`, dep.UserID).Scan(&balance); err != nil {
		return Deployment{}, 0, err
	}

	var activeCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM deployments WHERE user_id = $1 AND status IN ('starting', 'running', 'simulated')
	`, dep.UserID).Scan(&activeCount); err != nil {
		return Deployment{}, 0, err
	}
	if activeCount >= maxActive {
		return Deployment{}, balance, ErrDeploymentLimit
	}

	if dep.CostCredits > 0 {
		if balance < dep.CostCredits {
			return Deployment{}, balance, ErrInsufficientCredits
		}
		if err := tx.QueryRow(ctx, `
			UPDATE users SET balance = balance - $1 WHERE id = $2 RETURNING balance
		`, dep.CostCredits, dep.UserID).Scan(&balance); err != nil {
			return Deployment{}, 0, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
			VALUES ($1, $2, 'pod_deploy', $3, $4, $5, $6)
		`, ledgerID, dep.UserID, -dep.CostCredits, balance, dep.ID, marshalMeta(map[string]any{"name": dep.Name, "template": dep.Template})); err != nil {
			return Deployment{}, 0, err
		}
	}

	var out Deployment
	hardeningBytes := []byte("{}")
	if len(dep.Hardening) > 0 {
		hardeningBytes = dep.Hardening
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO deployments (id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
	`, dep.ID, dep.UserID, dep.Name, dep.Template, dep.Runtime, dep.ContainerName, dep.Status, dep.SecurityScore, hardeningBytes, dep.CostCredits).Scan(
		&out.ID, &out.UserID, &out.Name, &out.Template, &out.Runtime, &out.ContainerName,
		&out.Status, &out.SecurityScore, &out.Hardening, &out.CostCredits, &out.CreatedAt, &out.StoppedAt,
	); err != nil {
		return Deployment{}, 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Deployment{}, 0, err
	}
	return out, balance, nil
}

func (s *Store) FinalizeDeploymentStart(ctx context.Context, userID, depID, containerName, status string, securityScore int, hardening json.RawMessage) (Deployment, error) {
	var out Deployment
	if len(hardening) == 0 {
		hardening = json.RawMessage("{}")
	}
	err := s.pool.QueryRow(ctx, `
		UPDATE deployments
		SET container_name = $1, status = $2, security_score = $3, hardening = $4
		WHERE id = $5 AND user_id = $6 AND status = 'starting'
		RETURNING id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
	`, containerName, status, securityScore, []byte(hardening), depID, userID).Scan(
		&out.ID, &out.UserID, &out.Name, &out.Template, &out.Runtime, &out.ContainerName,
		&out.Status, &out.SecurityScore, &out.Hardening, &out.CostCredits, &out.CreatedAt, &out.StoppedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return out, err
}

func (s *Store) FailAndRefundDeployment(ctx context.Context, userID, depID, refundLedgerID string, costCredits int64, reason string) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE deployments SET status = 'failed', stopped_at = NOW()
		WHERE id = $1 AND user_id = $2 AND status = 'starting'
	`, depID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return tx.Commit(ctx)
	}

	if costCredits > 0 {
		var bal int64
		if err := tx.QueryRow(ctx, `
			UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance
		`, costCredits, userID).Scan(&bal); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, user_id, kind, delta, balance_after, ref_id, metadata)
			VALUES ($1, $2, 'pod_refund', $3, $4, $5, $6)
		`, refundLedgerID, userID, costCredits, bal, depID, marshalMeta(map[string]any{"reason": reason})); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// ListStaleStartingDeployments returns starting deployments older than the given duration for recovery cleanup.
func (s *Store) ListStaleStartingDeployments(ctx context.Context, olderThan time.Duration, limit int) ([]Deployment, error) {
	if limit <= 0 {
		limit = 20
	}
	cutoff := time.Now().Add(-olderThan)
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
		FROM deployments
		WHERE status = 'starting' AND created_at < $1
		ORDER BY created_at ASC
		LIMIT $2
	`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []Deployment{}
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.Template, &d.Runtime, &d.ContainerName, &d.Status, &d.SecurityScore, &d.Hardening, &d.CostCredits, &d.CreatedAt, &d.StoppedAt); err != nil {
			return nil, err
		}
		items = append(items, d)
	}
	return items, rows.Err()
}

func (s *Store) ListDeployments(ctx context.Context, userID string) ([]Deployment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
		FROM deployments
		WHERE user_id = $1
		ORDER BY created_at DESC
		LIMIT 20
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []Deployment{}
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.Template, &d.Runtime, &d.ContainerName, &d.Status, &d.SecurityScore, &d.Hardening, &d.CostCredits, &d.CreatedAt, &d.StoppedAt); err != nil {
			return nil, err
		}
		items = append(items, d)
	}
	return items, rows.Err()
}

func (s *Store) GetDeployment(ctx context.Context, userID, depID string) (Deployment, error) {
	var d Deployment
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
		FROM deployments
		WHERE id = $1 AND user_id = $2
	`, depID, userID).Scan(&d.ID, &d.UserID, &d.Name, &d.Template, &d.Runtime, &d.ContainerName, &d.Status, &d.SecurityScore, &d.Hardening, &d.CostCredits, &d.CreatedAt, &d.StoppedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return d, err
}

func (s *Store) UpdateDeploymentStatus(ctx context.Context, userID, depID, status string, stopped bool) (Deployment, error) {
	var d Deployment
	query := `
		UPDATE deployments
		SET status = $1,
		    stopped_at = CASE WHEN $2 THEN COALESCE(stopped_at, NOW()) ELSE stopped_at END
		WHERE id = $3 AND user_id = $4
		RETURNING id, user_id, name, template, runtime, container_name, status, security_score, hardening, cost_credits, created_at, stopped_at
	`
	err := s.pool.QueryRow(ctx, query, status, stopped, depID, userID).Scan(
		&d.ID, &d.UserID, &d.Name, &d.Template, &d.Runtime, &d.ContainerName,
		&d.Status, &d.SecurityScore, &d.Hardening, &d.CostCredits, &d.CreatedAt, &d.StoppedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return d, err
}

func (s *Store) ListLedger(ctx context.Context, userID string, limit int) ([]LedgerEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, kind, delta, balance_after, ref_id, metadata, created_at
		FROM ledger_entries
		WHERE user_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := []LedgerEntry{}
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.UserID, &e.Kind, &e.Delta, &e.BalanceAfter, &e.RefID, &e.Metadata, &e.CreatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *Store) ListPayments(ctx context.Context, userID string, limit int) ([]Payment, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, provider, order_id, provider_tx_id, provider_event_id, amount, status, payment_url, qr_string, created_at, completed_at
		FROM payments
		WHERE user_id = $1
		ORDER BY created_at DESC
		LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []Payment{}
	for rows.Next() {
		var p Payment
		if err := rows.Scan(
			&p.ID, &p.UserID, &p.Provider, &p.OrderID, &p.ProviderTxID,
			&p.ProviderEventID, &p.Amount, &p.Status, &p.PaymentURL, &p.QRString,
			&p.CreatedAt, &p.CompletedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, p)
	}
	return items, rows.Err()
}

func (s *Store) SumLedger(ctx context.Context, userID string) (int64, error) {
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(delta), 0) FROM ledger_entries WHERE user_id = $1`, userID).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum ledger: %w", err)
	}
	return total, nil
}
