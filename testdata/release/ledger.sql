-- Run once per disposable database. Only the restore account can change a fence.
CREATE TABLE public.ledger (
    id smallint PRIMARY KEY CHECK (id = 1),
    generation numeric(20,0) NOT NULL CHECK (generation BETWEEN 1 AND 18446744073709551615),
    incarnation numeric(20,0) NOT NULL CHECK (incarnation BETWEEN 1 AND 18446744073709551615),
    balance bigint NOT NULL CHECK (balance >= 0)
);
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
CREATE FUNCTION public.increment_ledger(g numeric, i numeric, prior bigint)
RETURNS SETOF bigint LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog AS $$
    UPDATE public.ledger SET balance = balance + 1
      WHERE id = 1 AND generation = g AND incarnation = i AND balance = prior
      RETURNING balance
$$;
REVOKE ALL ON FUNCTION public.increment_ledger(numeric,numeric,bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.increment_ledger(numeric,numeric,bigint) TO actor_writer;
