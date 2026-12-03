CREATE TABLE public.hypeman_auth_spent_assertions (
    id         TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX hypeman_auth_spent_assertions_expires_at
    ON public.hypeman_auth_spent_assertions (expires_at);
