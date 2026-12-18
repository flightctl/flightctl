package infra

import (
	"reflect"
	"testing"
)

func TestPSQLQueryArgs(t *testing.T) {
	query, variables, err := PSQLQueryArgs(
		"SELECT name FROM devices WHERE org_id = $1 AND name = $2",
		"org-id",
		"device-id",
	)
	if err != nil {
		t.Fatalf("PSQLQueryArgs returned an error: %v", err)
	}

	const expectedQuery = "SELECT name FROM devices WHERE org_id = :'flightctl_query_arg_1' AND name = :'flightctl_query_arg_2'"
	if query != expectedQuery {
		t.Fatalf("query = %q, want %q", query, expectedQuery)
	}
	expectedVariables := []string{
		"flightctl_query_arg_1=org-id",
		"flightctl_query_arg_2=device-id",
	}
	if !reflect.DeepEqual(variables, expectedVariables) {
		t.Fatalf("variables = %#v, want %#v", variables, expectedVariables)
	}
}

func TestPSQLQueryArgsRequiresEveryParameter(t *testing.T) {
	_, _, err := PSQLQueryArgs("SELECT $1", "one", "two")
	if err == nil {
		t.Fatal("PSQLQueryArgs returned nil error for a missing parameter")
	}
}
