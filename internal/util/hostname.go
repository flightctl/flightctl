package util

import "strings"

// ReplaceHostnamePrefix replaces the prefix of the first label of hostname and
// reports whether hostname had that prefix. The prefix is either the whole
// first label, as in api.example.com, or the start of it followed by a hyphen,
// as in api-rhem.example.com. The hyphenated form is what the Helm chart
// generates for single-level hostnames, which single-level wildcard
// certificates such as *.example.com cover.
//
// Clients derive the hostnames of services they are not told about from the
// hostname of the API they connect to, so they have to recognize both forms.
// When hostname does not have the prefix, it is returned unchanged.
//
// The match is a heuristic, as it has been for the dot form: a deployment that
// serves every service from one host whose name happens to start with the
// prefix cannot be told apart from a chart-generated route hostname. Nothing in
// the hostname, the port or the path distinguishes the two, so recognizing the
// hyphenated form widens that ambiguity rather than introducing it. A Podman
// deployment, whose base domain defaults to the host FQDN, is the case to watch:
// a host named api-gateway.example.com now derives sibling hostnames where it
// previously used the same-host /_/remote-access and /_/imagebuilder paths.
//
// Deployments in that position either pick a base domain whose first label is
// not api or agent-api, as the installation documentation requires, or configure
// the endpoint explicitly, such as remote-access-service in the agent
// configuration, which skips derivation. Resolving the ambiguity properly needs
// the API to publish its endpoints, so that clients stop deriving them at all.
func ReplaceHostnamePrefix(hostname, prefix, replacement string) (string, bool) {
	rest, found := strings.CutPrefix(hostname, prefix)
	if !found || (!strings.HasPrefix(rest, ".") && !strings.HasPrefix(rest, "-")) {
		return hostname, false
	}
	return replacement + rest, true
}
