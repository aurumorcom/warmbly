SET LOCAL lock_timeout = '10s';

-- Expand contact_social_identities to hold profile-only channels (youtube, x) alongside GraphKit outreach channels.
-- NOT VALID here; 000483 validates it under SHARE UPDATE EXCLUSIVE lock.
ALTER TABLE public.contact_social_identities DROP CONSTRAINT IF EXISTS contact_social_identities_channel_check;
ALTER TABLE public.contact_social_identities
    ADD CONSTRAINT contact_social_identities_channel_check
    CHECK (channel IN ('linkedin', 'instagram', 'whatsapp', 'telegram', 'facebook', 'youtube', 'x')) NOT VALID;
