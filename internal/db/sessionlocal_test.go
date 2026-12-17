package db

import (
	"bytes"
	"testing"
)

func TestSessionLocalWriter(t *testing.T) {
	in := "SET statement_timeout = 0;\n" +
		"SET transaction_timeout = 0;\n" +
		"SELECT pg_catalog.set_config('search_path', '', false);\n" +
		"SET default_table_access_method = heap;\n" +
		"CREATE SCHEMA \"public\";\n" +
		"ALTER SCHEMA \"public\" OWNER TO \"pg_database_owner\";\n" +
		"COMMENT ON SCHEMA \"public\" IS 'standard public schema';\n" +
		"CREATE SCHEMA \"app\";\n" +
		"ALTER TABLE \"public\".\"users\" OWNER TO \"sls-user\";\n" +
		"ALTER FUNCTION \"public\".\"f\"() OWNER TO \"sls-user\";\n" +
		"REVOKE USAGE ON SCHEMA \"public\" FROM PUBLIC;\n" +
		"GRANT ALL ON TABLE \"public\".\"users\" TO \"reader\";\n" +
		"ALTER DEFAULT PRIVILEGES FOR ROLE \"sls-user\" IN SCHEMA \"public\" GRANT SELECT ON TABLES TO \"reader\";\n" +
		"CREATE FUNCTION f() RETURNS int\n    SET search_path TO 'public'\n    AS $$ select 1 $$;\n" +
		"COPY public.t (a) FROM stdin;\n" +
		"SET x = 1;\n" + // data, not a statement
		"GRANT ALL ON TABLE x TO y;\n" + // data too
		"\\.\n" +
		"SET client_min_messages = warning;\n" +
		"SELECT 1;" // no trailing newline
	want := "SET LOCAL statement_timeout = 0;\n" +
		"SELECT pg_catalog.set_config('search_path', '', true);\n" +
		"SET LOCAL default_table_access_method = heap;\n" +
		"CREATE SCHEMA \"app\";\n" +
		"CREATE FUNCTION f() RETURNS int\n    SET search_path TO 'public'\n    AS $$ select 1 $$;\n" +
		"COPY public.t (a) FROM stdin;\n" +
		"SET x = 1;\n" +
		"GRANT ALL ON TABLE x TO y;\n" +
		"\\.\n" +
		"SET LOCAL client_min_messages = warning;\n" +
		"SELECT 1;"
	// Feed it in awkward pieces so lines straddle writes.
	for _, size := range []int{1, 3, 17, len(in)} {
		var out bytes.Buffer
		w := NewSessionLocalWriter(&out)
		for i := 0; i < len(in); i += size {
			end := min(i+size, len(in))
			if _, err := w.Write([]byte(in[i:end])); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("chunk %d:\n%s\nwant:\n%s", size, out.String(), want)
		}
	}
}
