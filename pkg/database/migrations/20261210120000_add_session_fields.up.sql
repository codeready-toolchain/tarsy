BEGIN;
ALTER TABLE "public"."alert_sessions" ADD COLUMN "fields" jsonb NULL;
COMMIT;
