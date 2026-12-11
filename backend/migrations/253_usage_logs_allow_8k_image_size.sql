-- Allow '8K' in usage_logs_image_billing_size_check for Gemini Nano Banana 3 8K
-- image generation billing tiers. Uses NOT VALID to avoid scanning existing rows
-- on production usage_logs while enforcing the constraint for new writes immediately.

ALTER TABLE usage_logs
    DROP CONSTRAINT IF EXISTS usage_logs_image_billing_size_check;

ALTER TABLE usage_logs
    ADD CONSTRAINT usage_logs_image_billing_size_check
    CHECK (
        image_count <= 0
        OR billing_mode = 'video'
        OR COALESCE(video_count, 0) > 0
        OR (
            image_size IS NOT NULL
            AND image_size IN ('1K', '2K', '4K', '8K', 'mixed')
        )
    ) NOT VALID;
