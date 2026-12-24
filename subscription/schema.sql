-- Tables du module pour Postgres, telles que Migrate les crée.
CREATE TABLE billing_payments (
    id character varying(36) NOT NULL,
    owner character varying(64) NOT NULL,
    kind character varying(16) NOT NULL,
    status character varying(16) NOT NULL,
    amount_cents bigint NOT NULL,
    currency character varying(3) NOT NULL,
    description character varying(255) DEFAULT ''::character varying NOT NULL,
    meta text DEFAULT ''::text NOT NULL,
    offer text,
    checkout_id character varying(100) DEFAULT ''::character varying NOT NULL,
    transaction_id character varying(100) DEFAULT ''::character varying NOT NULL,
    transaction_code character varying(64) DEFAULT ''::character varying NOT NULL,
    present boolean DEFAULT false NOT NULL,
    submitted_at timestamp with time zone,
    next_check_at timestamp with time zone,
    period_start timestamp with time zone,
    period_end timestamp with time zone,
    paid_at timestamp with time zone,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);
CREATE TABLE billing_subscriptions (
    owner character varying(64) NOT NULL,
    customer character varying(100) NOT NULL,
    status character varying(16) NOT NULL,
    plan character varying(64) DEFAULT ''::character varying NOT NULL,
    description character varying(255) DEFAULT ''::character varying NOT NULL,
    amount_cents bigint DEFAULT 0 NOT NULL,
    months bigint DEFAULT 0 NOT NULL,
    days bigint DEFAULT 0 NOT NULL,
    anchor bigint DEFAULT 0 NOT NULL,
    period_start timestamp with time zone,
    period_end timestamp with time zone,
    next_charge_at timestamp with time zone,
    planned_charge_at timestamp with time zone, -- depuis v0.2.0
    attempts bigint DEFAULT 0 NOT NULL,
    cancel_at_end boolean DEFAULT false NOT NULL,
    card_token character varying(100) DEFAULT ''::character varying NOT NULL,
    card_last4 character varying(4) DEFAULT ''::character varying NOT NULL,
    card_type character varying(32) DEFAULT ''::character varying NOT NULL,
    lock_id character varying(36) DEFAULT ''::character varying NOT NULL,
    lock_until timestamp with time zone,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);
ALTER TABLE ONLY billing_payments
    ADD CONSTRAINT billing_payments_pkey PRIMARY KEY (id);
ALTER TABLE ONLY billing_subscriptions
    ADD CONSTRAINT billing_subscriptions_pkey PRIMARY KEY (owner);
CREATE INDEX idx_billing_payments_checkout_id ON billing_payments USING btree (checkout_id);
CREATE INDEX idx_billing_payments_created_at ON billing_payments USING btree (created_at);
CREATE INDEX idx_billing_payments_owner ON billing_payments USING btree (owner);
CREATE INDEX idx_billing_payments_status ON billing_payments USING btree (status);
CREATE INDEX idx_billing_subscriptions_next_charge_at ON billing_subscriptions USING btree (next_charge_at);
CREATE INDEX idx_billing_subscriptions_status ON billing_subscriptions USING btree (status);
