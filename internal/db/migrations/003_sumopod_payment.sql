ALTER TABLE topup_orders
  ADD COLUMN IF NOT EXISTS provider_payment_id TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS payment_link_url TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS payment_method TEXT NOT NULL DEFAULT 'QRIS',
  ADD COLUMN IF NOT EXISTS net_amount BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_topups_provider_payment_id
  ON topup_orders(provider_payment_id)
  WHERE provider_payment_id <> '';
