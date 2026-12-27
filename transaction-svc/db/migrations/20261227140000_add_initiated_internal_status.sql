-- +goose Up
-- +goose NO TRANSACTION
ALTER TYPE internal_status ADD VALUE IF NOT EXISTS 'INITIATED';

-- +goose Down
-- PostgreSQL does not support removing individual enum values safely in-place.
