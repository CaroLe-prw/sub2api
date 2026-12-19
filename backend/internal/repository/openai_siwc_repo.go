package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type openAISIWCRepository struct {
	db *sql.DB
}

func NewOpenAISIWCRepository(db *sql.DB) service.OpenAISIWCRepository {
	return &openAISIWCRepository{db: db}
}

func (r *openAISIWCRepository) SIWCRegistration(ctx context.Context, id int64, host string) (string, string, error) {
	var saved, ciphertext string
	err := r.db.QueryRowContext(ctx, `INSERT INTO openai_siwc_credentials(account_id,host_id) VALUES($1,$2)
 ON CONFLICT(account_id) DO UPDATE SET account_id=EXCLUDED.account_id RETURNING host_id,credentials_ciphertext`, id, host).Scan(&saved, &ciphertext)
	return saved, ciphertext, err
}

func (r *openAISIWCRepository) ResetSIWCRegistration(ctx context.Context, id int64, expected, host string) (string, error) {
	var saved string
	err := r.db.QueryRowContext(ctx, `UPDATE openai_siwc_credentials SET host_id=$3,updated_at=NOW() WHERE account_id=$1 AND credentials_ciphertext=$2 RETURNING host_id`, id, expected, host).Scan(&saved)
	return saved, err
}

func (r *openAISIWCRepository) GetSIWCCredentials(ctx context.Context, id int64) (string, error) {
	var ciphertext string
	err := r.db.QueryRowContext(ctx, `SELECT credentials_ciphertext FROM openai_siwc_credentials WHERE account_id=$1`, id).Scan(&ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ciphertext, err
}

func (r *openAISIWCRepository) SaveSIWCCredentials(ctx context.Context, id int64, credentials map[string]any, expected, replacement string, exactCredentials bool) (bool, error) {
	raw, err := json.Marshal(credentials)
	if err != nil {
		return false, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var locked int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE id=$1 AND deleted_at IS NULL AND platform='openai' AND type='oauth' AND parent_account_id IS NULL
 AND (($3 AND credentials=$2::jsonb) OR (NOT $3
 AND credentials->>'chatgpt_account_id' IS NOT DISTINCT FROM ($2::jsonb)->>'chatgpt_account_id'
 AND credentials->>'chatgpt_user_id' IS NOT DISTINCT FROM ($2::jsonb)->>'chatgpt_user_id'
 AND credentials->>'email' IS NOT DISTINCT FROM ($2::jsonb)->>'email'))
 FOR UPDATE`, id, string(raw), exactCredentials).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE openai_siwc_credentials SET credentials_ciphertext=$3,updated_at=NOW() WHERE account_id=$1 AND credentials_ciphertext=$2`, id, expected, replacement)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

func (r *openAISIWCRepository) ListSIWCAccountIDs(ctx context.Context) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT c.account_id FROM openai_siwc_credentials c JOIN accounts a ON a.id=c.account_id
 WHERE a.deleted_at IS NULL AND a.platform='openai' AND a.type='oauth' AND a.parent_account_id IS NULL
 AND COALESCE(c.credentials_ciphertext,'')<>'' ORDER BY c.account_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *openAISIWCRepository) PauseSIWCGrant(ctx context.Context, a *service.Account, expected string, permanent bool, until time.Time, reason string) (bool, error) {
	if a == nil || expected == "" {
		return false, nil
	}
	raw, err := json.Marshal(a.Credentials)
	if err != nil {
		return false, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT a.id FROM accounts a
 JOIN openai_siwc_credentials c ON c.account_id=a.id
 WHERE a.id=$1 AND a.deleted_at IS NULL AND a.platform='openai' AND a.type='oauth'
 AND a.parent_account_id IS NULL AND a.extra->>'openai_siwc'='true'
 AND a.status='active' AND a.schedulable=TRUE
 AND a.credentials=$2::jsonb AND a.proxy_id IS NOT DISTINCT FROM $3
 AND c.credentials_ciphertext=$4
 FOR UPDATE OF a,c`, a.ID, string(raw), a.ProxyID, expected).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if permanent {
		_, err = tx.ExecContext(ctx, `UPDATE accounts SET status='error',schedulable=FALSE,error_message=$2,updated_at=NOW() WHERE id=$1`, id, reason)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE accounts SET
 temp_unschedulable_until=GREATEST(temp_unschedulable_until,$2),
 temp_unschedulable_reason=CASE WHEN temp_unschedulable_until IS NULL OR temp_unschedulable_until<=$2 THEN $3 ELSE temp_unschedulable_reason END,
 updated_at=NOW() WHERE id=$1`, id, until, reason)
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO scheduler_outbox(event_type,account_id) VALUES($1,$2)`, service.SchedulerOutboxEventAccountChanged, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
