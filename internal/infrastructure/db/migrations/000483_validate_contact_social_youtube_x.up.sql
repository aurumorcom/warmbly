-- Validates the channel CHECK 000482 re-added NOT VALID under SHARE UPDATE EXCLUSIVE lock so writes continue.
ALTER TABLE public.contact_social_identities VALIDATE CONSTRAINT contact_social_identities_channel_check;
