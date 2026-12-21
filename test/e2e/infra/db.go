package infra

import (
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"
)

// ParameterizedDBQuerier is implemented by infrastructure providers that can
// execute a query with PostgreSQL parameters when the database is external.
// It is intentionally optional so existing providers that only support raw
// queries keep the legacy QueryDB API.
type ParameterizedDBQuerier interface {
	QueryDBExternalWithParams(sql string, args ...any) (string, error)
}

// PSQLQueryArgs converts PostgreSQL positional parameters to psql variables.
// The values are passed separately to psql with -v, so callers do not need to
// interpolate user or resource identifiers into SQL text.
func PSQLQueryArgs(sql string, args ...any) (string, []string, error) {
	variables := make([]string, 0, len(args))
	for i := len(args); i >= 1; i-- {
		placeholder := fmt.Sprintf("$%d", i)
		if !strings.Contains(sql, placeholder) {
			return "", nil, fmt.Errorf("PSQLQueryArgs: query is missing parameter %s", placeholder)
		}
		variable := fmt.Sprintf("flightctl_query_arg_%d", i)
		sql = strings.ReplaceAll(sql, placeholder, ":'"+variable+"'")
		variables = append([]string{variable + "=" + fmt.Sprint(args[i-1])}, variables...)
	}
	return sql, variables, nil
}

// ParseDBParamsFromAPIConfig parses database connection parameters from the raw YAML
// content of the API service config (the "database" block). It applies defaults for
// port (5432) and dbname (flightctl), and validates that hostname is present.
// Provider-specific credential fields (user, password) are left empty if absent —
// each provider fills them from its own secret source.
func ParseDBParamsFromAPIConfig(raw string) (DBConnectionParams, error) {
	var root map[string]interface{}
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return DBConnectionParams{}, fmt.Errorf("ParseDBParamsFromAPIConfig: parse config YAML: %w", err)
	}

	params := DBConnectionParams{
		Port:   "5432",
		DBName: "flightctl",
	}

	if db, ok := root["database"].(map[string]interface{}); ok {
		if v, ok := db["hostname"].(string); ok && v != "" {
			params.Hostname = v
		}
		if v, ok := db["port"]; ok {
			params.Port = fmt.Sprintf("%v", v)
		}
		if v, ok := db["name"].(string); ok && v != "" {
			params.DBName = v
		}
		if v, ok := db["user"].(string); ok && v != "" {
			params.User = v
		}
		if v, ok := db["password"].(string); ok && v != "" {
			params.Password = v
		}
		if v, ok := db["sslmode"].(string); ok {
			params.SSLMode = v
		}
		if v, ok := db["sslrootcert"].(string); ok {
			params.SSLRootCert = v
		}
		if v, ok := db["sslcert"].(string); ok {
			params.SSLCert = v
		}
		if v, ok := db["sslkey"].(string); ok {
			params.SSLKey = v
		}
	}

	if params.Hostname == "" {
		return DBConnectionParams{}, fmt.Errorf("ParseDBParamsFromAPIConfig: database.hostname not found in API config")
	}

	return params, nil
}

// QueryDB executes a psql query against the flightctl PostgreSQL database and returns
// the trimmed output.
//
// When the built-in flightctl-db pod/container is available (Helm db.type=builtin or
// Quadlet db.type=builtin), the query is executed via psql inside that pod using
// ExecInService. When the built-in workload is absent (external DB), the query is
// delegated to InfraProvider.QueryDBExternal, which uses a deployment-specific
// mechanism (a short-lived K8s Job or a direct pgx connection from the test binary).
func QueryDB(p *Providers, sql string) (string, error) {
	if p == nil || p.Infra == nil {
		return "", fmt.Errorf("QueryDB: providers not initialized")
	}
	if p.Infra.BuiltinDatabaseWorkloadAvailable() {
		output, err := p.Infra.ExecInService(ServiceDB, []string{
			"psql", "-d", "flightctl", "-t", "-A", "-c", sql,
		})
		if err != nil {
			return "", fmt.Errorf("psql query failed: %w; output: %s", err, strings.TrimSpace(output))
		}
		return strings.TrimSpace(output), nil
	}
	return p.Infra.QueryDBExternal(sql)
}

// QueryDBWithParams executes a parameterized PostgreSQL query against the
// flightctl database and returns the trimmed output.
func QueryDBWithParams(p *Providers, sql string, args ...any) (string, error) {
	if p == nil || p.Infra == nil {
		return "", fmt.Errorf("QueryDBWithParams: providers not initialized")
	}
	if p.Infra.BuiltinDatabaseWorkloadAvailable() {
		psqlSQL, variables, err := PSQLQueryArgs(sql, args...)
		if err != nil {
			return "", err
		}
		command := []string{"psql", "-d", "flightctl", "-t", "-A"}
		for _, variable := range variables {
			command = append(command, "-v", variable)
		}
		command = append(command, "-f", "-")
		output, err := p.Infra.ExecInServiceWithStdin(ServiceDB, command, strings.NewReader(psqlSQL))
		if err != nil {
			return "", fmt.Errorf("psql query failed: %w; output: %s", err, strings.TrimSpace(output))
		}
		return strings.TrimSpace(output), nil
	}

	querier, ok := p.Infra.(ParameterizedDBQuerier)
	if !ok {
		return "", fmt.Errorf("QueryDBWithParams: infrastructure provider does not support parameters")
	}
	return querier.QueryDBExternalWithParams(sql, args...)
}
