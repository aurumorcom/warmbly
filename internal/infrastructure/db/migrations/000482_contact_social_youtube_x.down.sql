SET LOCAL lock_timeout = '10s';

-- Rollback narrows the check back to the five outreach channels. Any youtube/x rows must be removed before validation.
ALTER TABLE public.contact_social_identities DROP CONSTRAINT IF EXISTS contact_social_identities_channel_check;
ALTER TABLE public.contact_social_identities
    ADD CONSTRAINT contact_social_identities_channel_check
    CHECK (channel IN ('linkedin', 'instagram', 'whatsapp', 'telegram', 'facebook')) NOT VALID;
