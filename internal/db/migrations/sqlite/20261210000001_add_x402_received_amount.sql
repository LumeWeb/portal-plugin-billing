-- +goose Up
ALTER TABLE billing_x402_nonces ADD COLUMN received_amount DECIMAL(20,10) DEFAULT NULL;

-- +goose Down
ALTER TABLE billing_x402_nonces DROP COLUMN received_amount;
