SET LOCAL lock_timeout = '10s';

-- Keep youtube/x allowed across the rollback window so mixed-version writes from newer instances continue to succeed.
ALTER TABLE public.contact_social_identities DROP CONSTRAINT IF EXISTS contact_social_identities_channel_check;
ALTER TABLE public.contact_social_identities
    ADD CONSTRAINT contact_social_identities_channel_check
    CHECK (channel IN ('linkedin', 'instagram', 'whatsapp', 'telegram', 'facebook', 'youtube', 'x')) NOT VALID;
