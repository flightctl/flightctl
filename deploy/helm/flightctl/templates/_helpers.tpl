{{- define "flightctl.enableOpenShiftExtensions" }}
  {{- $isOpenShift := "false" }}
  {{- if eq .Values.global.enableOpenShiftExtensions "true" }}
    {{- $isOpenShift = "true" }}
  {{- else if eq .Values.global.enableOpenShiftExtensions "auto" }}
    {{- if .Capabilities.APIVersions.Has "config.openshift.io/v1" -}}
      {{- $isOpenShift = "true" }}
    {{- end }}
  {{- end }}
  {{- $isOpenShift }}
{{- end }}

{{- define "flightctl.registrySeedSource" -}}
  {{- $credentials := .Values.registryCredentials | default dict -}}
  {{- $seed := $credentials.seed | default dict -}}
  {{- if $seed.enabled -}}
    {{- $source := $seed.source | default dict -}}
    {{- if and (empty $source) (eq (include "flightctl.enableOpenShiftExtensions" .) "true") -}}
      {{- $source = dict "secretRef" (dict "namespace" "openshift-config" "name" "pull-secret" "key" ".dockerconfigjson") -}}
    {{- end -}}
    {{- $hasSecret := hasKey $source "secretRef" -}}
    {{- $hasFile := hasKey $source "authFile" -}}
    {{- if eq $hasSecret $hasFile -}}
      {{- fail "registryCredentials.seed.source requires exactly one of secretRef or authFile" -}}
    {{- end -}}
    {{- if $hasSecret -}}
      {{- $ref := $source.secretRef -}}
      {{- if not (and (trim ($ref.namespace | default "")) (trim ($ref.name | default "")) (trim ($ref.key | default ""))) -}}
        {{- fail "registryCredentials.seed.source.secretRef requires nonblank namespace, name, and key" -}}
      {{- end -}}
    {{- else if not (trim $source.authFile) -}}
      {{- fail "registryCredentials.seed.source.authFile must be nonblank" -}}
    {{- end -}}
    {{- toYaml $source -}}
  {{- end -}}
{{- end -}}

{{- define "flightctl.enableMulticlusterExtensions" }}
  {{- $enabled := "false" }}
  {{- if eq .Values.global.enableMulticlusterExtensions "true" }}
    {{- $enabled = "true" }}
  {{- else if eq .Values.global.enableMulticlusterExtensions "auto" }}
    {{- /* Check if the MultiClusterEngine CRD exists */}}
    {{- if .Capabilities.APIVersions.Has "multicluster.openshift.io/v1" -}}
      {{- $enabled = "true" }}
    {{- end }}
  {{- end }}
  {{- $enabled }}
{{- end }}

{{- define "flightctl.initialLabelSyncMappingsConfigMapName" -}}
flightctl-initial-label-sync-mappings
{{- end -}}

{{- define "flightctl.initialLabelSyncMappingsMigrationConfigMapName" -}}
flightctl-initial-label-sync-mappings-migration
{{- end -}}

{{- define "flightctl.initialLabelSyncMappingsSourceConfigMapName" -}}
{{- if .Release.IsUpgrade -}}
{{ include "flightctl.initialLabelSyncMappingsMigrationConfigMapName" . }}
{{- else -}}
{{ include "flightctl.initialLabelSyncMappingsConfigMapName" . }}
{{- end -}}
{{- end -}}

{{- define "flightctl.initialLabelSyncMappingsDirectory" -}}
/etc/flightctl/label-sync
{{- end -}}

{{- define "flightctl.initialLabelSyncMappingsFile" -}}
{{ include "flightctl.initialLabelSyncMappingsDirectory" . }}/mappings.yaml
{{- end -}}

{{- define "flightctl.getBaseDomain" }}
  {{- $baseDomain := "" }}
  {{- if .Values.global.baseDomain }}
    {{- $baseDomain = .Values.global.baseDomain }}
  {{- else }}
    {{- $isOpenShift := (include "flightctl.enableOpenShiftExtensions" . )}}
    {{- if eq $isOpenShift "true"}}
      {{- /* For OpenShift deployments, try to lookup the base domain */}}
      {{- $dnsConfig := (lookup "config.openshift.io/v1" "DNS" "" "cluster") }}
      {{- if and $dnsConfig $dnsConfig.spec $dnsConfig.spec.baseDomain }}
        {{- $openShiftBaseDomain := $dnsConfig.spec.baseDomain }}
        {{- if .noNs }}
          {{- $baseDomain = printf "apps.%s" $openShiftBaseDomain }}
        {{- else }}
          {{- $baseDomain = printf "%s.apps.%s" .Release.Namespace $openShiftBaseDomain }}
        {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
  {{- if empty $baseDomain }}
    {{- fail "Unable to determine base domain. Please set global.baseDomain or deploy on OpenShift" }}
  {{- end }}
  {{- $baseDomain }}
{{- end }}

{{- /*
Default hostname prefix of every externally exposed component, keyed by the
component names accepted by global.hostnames.prefixes and
global.hostnames.overrides.
*/}}
{{- define "flightctl.hostnamePrefixDefaults" -}}
{{- dict
      "ui" "ui"
      "api" "api"
      "agentApi" "agent-api"
      "cliArtifacts" "cli-artifacts"
      "telemetry" "telemetry"
      "alertmanagerProxy" "alertmanager-proxy"
      "imagebuilderApi" "imagebuilder-api"
      "remoteAccess" "remote-access"
      "agentRemoteAccess" "agent-remote-access"
   | toJson -}}
{{- end -}}

{{- /*
Get the external hostname of a component.

The hostname is global.hostnames.overrides.<component> when set, and
<prefix><separator><baseDomain> otherwise, where the prefix defaults to the
component's well-known prefix and the separator defaults to a dot. A hyphen
separator produces single-level hostnames such as ui-rhem.example.com, which
single-level wildcard certificates such as *.example.com cover.

Usage: {{- include "flightctl.getHostname" (dict "root" . "component" "ui") }}
*/}}
{{- define "flightctl.getHostname" }}
  {{- $root := .root }}
  {{- $component := .component }}
  {{- $prefixDefaults := include "flightctl.hostnamePrefixDefaults" $root | fromJson }}
  {{- if not (hasKey $prefixDefaults $component) }}
    {{- fail (printf "Unknown hostname component %q. Known components: %s" $component (join ", " (keys $prefixDefaults | sortAlpha))) }}
  {{- end }}
  {{- $hostnames := default dict $root.Values.global.hostnames }}
  {{- $override := get (default dict $hostnames.overrides) $component }}
  {{- if $override }}
    {{- $override }}
  {{- else }}
    {{- $prefix := default (get $prefixDefaults $component) (get (default dict $hostnames.prefixes) $component) }}
    {{- printf "%s%s%s" $prefix (default "." $hostnames.separator) (include "flightctl.getBaseDomain" $root) }}
  {{- end }}
{{- end }}

{{- /*
Derive the hostname of a service that clients reach by replacing the prefix of
another hostname, mirroring the derivation the CLI and the agent perform in
internal/cli/login.go and internal/agent/config/config.go: the first label is
the "from" prefix, either on its own or followed by a hyphen and the rest of the
label. Returns an empty string when the hostname does not have that prefix.

Usage: {{- include "flightctl.deriveHostname" (dict "hostname" $host "from" "api" "to" "remote-access") }}
*/}}
{{- define "flightctl.deriveHostname" }}
  {{- $hostname := .hostname }}
  {{- $from := .from }}
  {{- if or (hasPrefix (printf "%s." $from) $hostname) (hasPrefix (printf "%s-" $from) $hostname) }}
    {{- printf "%s%s" .to (substr (len $from) (len $hostname) $hostname) }}
  {{- end }}
{{- end }}

{{- /*
Fail when the hostnames the CLI and the agent derive from the API hostnames are
not the hostnames the chart exposes. Clients derive the remote access and image
builder endpoints from the API endpoints, so a custom prefix that breaks the
derivation would leave those endpoints unreachable. Only the chart-generated
routes are checked; with global.exposeServicesMethod set to none the endpoints
are published by an ingress the chart does not own.
*/}}
{{- define "flightctl.validateHostnames" }}
  {{- $exposeMethod := include "flightctl.getServiceExposeMethod" . }}
  {{- if or (eq $exposeMethod "route") (eq $exposeMethod "gateway") }}
    {{- $derived := list }}
    {{- if .Values.remoteAccess.enabled }}
      {{- $derived = append $derived (dict "component" "remoteAccess" "source" "api" "from" "api" "to" "remote-access" "disable" "remoteAccess.enabled") }}
      {{- $derived = append $derived (dict "component" "agentRemoteAccess" "source" "agentApi" "from" "agent-api" "to" "agent-remote-access" "disable" "remoteAccess.enabled") }}
    {{- end }}
    {{- if and .Values.imageBuilderApi .Values.imageBuilderApi.enabled }}
      {{- $derived = append $derived (dict "component" "imagebuilderApi" "source" "api" "from" "api" "to" "imagebuilder-api" "disable" "imageBuilderApi.enabled") }}
    {{- end }}
    {{- range $entry := $derived }}
      {{- $sourceHostname := include "flightctl.getHostname" (dict "root" $ "component" $entry.source) }}
      {{- $expected := include "flightctl.deriveHostname" (dict "hostname" $sourceHostname "from" $entry.from "to" $entry.to) }}
      {{- $actual := include "flightctl.getHostname" (dict "root" $ "component" $entry.component) }}
      {{- if not $expected }}
        {{- fail (printf "global.hostnames: the %s hostname %q has to start with %q or %q, because the CLI and the agent derive the %s endpoint from it. Customize it through global.hostnames.prefixes.%s and global.hostnames.separator, or set %s to false." $entry.source $sourceHostname (printf "%s." $entry.from) (printf "%s-" $entry.from) $entry.component $entry.source $entry.disable) }}
      {{- else if ne $expected $actual }}
        {{- fail (printf "global.hostnames: the %s hostname is %q, but the CLI and the agent derive %q from the %s hostname %q. Set global.hostnames.overrides.%s to %q, or set %s to false." $entry.component $actual $expected $entry.source $sourceHostname $entry.component $expected $entry.disable) }}
      {{- end }}
    {{- end }}
  {{- end }}
{{- end }}

{{- /*
Application name helper with optional override.
*/}}
{{- define "flightctl.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- /*
Standard Kubernetes/Helm recommended labels.
Usage: {{- include "flightctl.standardLabels" . | nindent X }}
*/}}
{{- define "flightctl.standardLabels" -}}
app.kubernetes.io/name: {{ include "flightctl.name" . }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion }}
{{- end }}
{{- end -}}

{{- define "flightctl.getOpenShiftOAuthServerUrl" }}
  {{- /* Returns the OpenShift OAuth server URL by looking up the oauth-openshift route */}}
  {{- $oauthRoute := (lookup "route.openshift.io/v1" "Route" "openshift-authentication" "oauth-openshift") }}
  {{- if and $oauthRoute $oauthRoute.spec $oauthRoute.spec.host }}
    {{- printf "https://%s" $oauthRoute.spec.host }}
  {{- else }}
    {{- fail "Unable to find oauth-openshift route in openshift-authentication namespace. For HyperShift or non-standard OpenShift clusters, you must manually set authorizationUrl, tokenUrl, and issuer in global.auth.openshift" }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOpenShiftOAuthAuthorizationUrl" }}
  {{- if .Values.global.auth.openshift.authorizationUrl }}
    {{- printf .Values.global.auth.openshift.authorizationUrl }}
  {{- else }}
    {{- $oauthUrl := (include "flightctl.getOpenShiftOAuthServerUrl" .) }}
    {{- printf "%s/oauth/authorize" $oauthUrl }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOpenShiftOAuthTokenUrl" }}
  {{- if .Values.global.auth.openshift.tokenUrl }}
    {{- printf .Values.global.auth.openshift.tokenUrl }}
  {{- else }}
    {{- $oauthUrl := (include "flightctl.getOpenShiftOAuthServerUrl" .) }}
    {{- printf "%s/oauth/token" $oauthUrl }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOpenShiftOAuthIssuer" }}
  {{- if .Values.global.auth.openshift.issuer }}
    {{- printf .Values.global.auth.openshift.issuer }}
  {{- else if .Values.global.auth.openshift.authorizationUrl }}
    {{- printf .Values.global.auth.openshift.authorizationUrl }}
  {{- else }}
    {{- $oauthUrl := (include "flightctl.getOpenShiftOAuthServerUrl" .) }}
    {{- printf "%s/oauth/authorize" $oauthUrl }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOpenShiftOAuthClientId" }}
  {{- if .Values.global.auth.openshift.clientId }}
    {{- printf .Values.global.auth.openshift.clientId }}
  {{- else }}
    {{- printf "flightctl-%s" .Release.Name }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOpenShiftProjectLabelFilter" }}
  {{- if .Values.global.auth.openshift.projectLabelFilter }}
    {{- printf .Values.global.auth.openshift.projectLabelFilter }}
  {{- else }}
    {{- printf "io.flightctl/instance=%s" .Release.Name }}
  {{- end }}
{{- end }}

{{/*
Get the OAuth client secret from values or lookup existing secret.
Uses a cached value in .Values to ensure consistency across all template evaluations.
*/}}
{{- define "flightctl.getOpenShiftOAuthClientSecret" }}
  {{- if .Values.global.auth.openshift.clientSecret }}
    {{- .Values.global.auth.openshift.clientSecret }}
  {{- else }}
    {{- $existingOAuthClient := (lookup "oauth.openshift.io/v1" "OAuthClient" "" (include "flightctl.getOpenShiftOAuthClientId" .)) }}
    {{- if $existingOAuthClient }}
      {{- if $existingOAuthClient.secret }}
        {{- $existingOAuthClient.secret }}
      {{- else }}
        {{- fail (printf "OAuthClient %s is missing secret – delete it or add the key." (include "flightctl.getOpenShiftOAuthClientId" .)) }}
      {{- end }}
    {{- else }}
      {{- if not (hasKey .Values "__generatedOAuthSecret") }}
        {{- $_ := set .Values "__generatedOAuthSecret" (randAlphaNum 32) }}
      {{- end }}
      {{- .Values.__generatedOAuthSecret -}}
    {{- end }}
  {{- end }}
{{- end }}

{{- define "flightctl.getHttpScheme" }}
  {{- if or (eq (include "flightctl.getServiceExposeMethod" . ) "route") .Values.global.baseDomainTlsSecretName }}
    {{- printf "https" }}
  {{- else }}
    {{- printf "http" }}
  {{- end }}
{{- end }}

{{- define "flightctl.getUIUrl" }}
  {{- $scheme := (include "flightctl.getHttpScheme" .) }}
  {{- $baseDomain := (include "flightctl.getBaseDomain" . )}}
  {{- $hostname := (include "flightctl.getHostname" (dict "root" . "component" "ui")) }}
  {{- $enableMulticlusterExtensions := (include "flightctl.enableMulticlusterExtensions" . )}}
  {{- if .Values.global.uiUrl }}
    {{- .Values.global.uiUrl }}
  {{- else if eq $enableMulticlusterExtensions "true" }}
    {{- $baseDomain := (include "flightctl.getBaseDomain" (deepCopy . | merge (dict "noNs" "true"))) }}
    {{- printf "%s://console-openshift-console.%s/edge" $scheme $baseDomain }}
  {{- else if eq (include "flightctl.getServiceExposeMethod" .) "nodePort" }}
    {{- printf "%s://%s:%v" $scheme $baseDomain .Values.dev.nodePorts.ui }}
  {{- else if eq (include "flightctl.getServiceExposeMethod" .) "gateway" }}
    {{- if and (eq $scheme "http") (not (eq (int .Values.global.gateway.ports.http) 80))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.http }}
    {{- else if and (eq $scheme "https") (not (eq (int .Values.global.gateway.ports.tls) 443))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.tls }}
    {{- else }}
      {{- printf "%s://%s" $scheme $hostname }}
    {{- end }}
  {{- else }}
    {{- printf "%s://%s" $scheme $hostname }}
  {{- end }}
{{- end }}

{{- define "flightctl.getServiceExposeMethod" }}
  {{- $exposeMethod := .Values.global.exposeServicesMethod }}
  {{- if eq (default dict .Values.dev).exposeServicesMethod "nodePort" }}
    {{- $exposeMethod = "nodePort" }}
  {{- else }}
    {{- if eq $exposeMethod "auto" }}
      {{- $isOpenShift := (include "flightctl.enableOpenShiftExtensions" . )}}
      {{- if eq $isOpenShift "true" }}
        {{- $exposeMethod = "route" }}
      {{- else if .Capabilities.APIVersions.Has "gateway.networking.k8s.io/v1" -}}
        {{- $exposeMethod = "gateway" }}
      {{- else }}
        {{- fail "Could not detect OpenShift, nor Gateway resources. Please set global.exposeServicesMethod" }}
      {{- end }}
    {{- end }}
  {{- end }}
  {{- $exposeMethod }}
{{- end }}

{{- /*
The components the Gateway exposes through TLS passthrough, as a JSON object
with a "listeners" list of {"name", "component"} entries. The listener name
doubles as the sectionName the matching TLSRoute attaches to.
*/}}
{{- define "flightctl.gatewayPassthroughListeners" }}
  {{- $listeners := list
        (dict "name" "api" "component" "api")
        (dict "name" "agent-api" "component" "agentApi") }}
  {{- if .Values.remoteAccess.enabled }}
    {{- $listeners = concat $listeners (list
          (dict "name" "remote-access" "component" "remoteAccess")
          (dict "name" "agent-remote-access" "component" "agentRemoteAccess")) }}
  {{- end }}
  {{- dict "listeners" $listeners | toJson }}
{{- end }}

{{- /*
Hostname of the single TLS passthrough listener of the Gateway, or an empty
string when one wildcard cannot cover every passthrough hostname and the
Gateway needs a listener per hostname instead. A wildcard matches exactly one
label, so it only covers hostnames that are a single label below the base
domain, which is what the default dot separator produces.
*/}}
{{- define "flightctl.getGatewayPassthroughWildcard" }}
  {{- $root := . }}
  {{- $suffix := printf ".%s" (include "flightctl.getBaseDomain" $root) }}
  {{- $wildcard := true }}
  {{- range $listener := (include "flightctl.gatewayPassthroughListeners" $root | fromJson).listeners }}
    {{- $hostname := include "flightctl.getHostname" (dict "root" $root "component" $listener.component) }}
    {{- if or (not (hasSuffix $suffix $hostname)) (contains "." (trimSuffix $suffix $hostname)) }}
      {{- $wildcard = false }}
    {{- end }}
  {{- end }}
  {{- if $wildcard }}
    {{- printf "*%s" $suffix }}
  {{- end }}
{{- end }}

{{- /*
Name of the Gateway listener a TLS passthrough route attaches to: the shared
wildcard listener when one covers every passthrough hostname, and the listener
dedicated to the route otherwise.

Usage: {{- include "flightctl.getGatewayPassthroughListenerName" (dict "root" . "name" "agent-api") }}
*/}}
{{- define "flightctl.getGatewayPassthroughListenerName" }}
  {{- if (include "flightctl.getGatewayPassthroughWildcard" .root) }}
    {{- print "api" }}
  {{- else }}
    {{- .name }}
  {{- end }}
{{- end }}

{{- define "flightctl.getApiUrl" }}
  {{- $baseDomain := (include "flightctl.getBaseDomain" . )}}
  {{- $hostname := (include "flightctl.getHostname" (dict "root" . "component" "api")) }}
  {{- if .Values.global.apiUrl }}
    {{- .Values.global.apiUrl }}
  {{- else if eq (include "flightctl.getServiceExposeMethod" .) "nodePort" }}
    {{- printf "https://%s:%v" $baseDomain .Values.dev.nodePorts.api }}
  {{- else if and (eq (include "flightctl.getServiceExposeMethod" .) "gateway") (not (eq (int .Values.global.gateway.ports.tls) 443)) }}
    {{- printf "https://%s:%v" $hostname .Values.global.gateway.ports.tls }}
  {{- else }}
    {{- printf "https://%s" $hostname }}
  {{- end }}
{{- end }}

{{- define "flightctl.getAgentApiUrl" }}
  {{- $hostname := (include "flightctl.getHostname" (dict "root" . "component" "agentApi")) }}
  {{- if .Values.global.agentApiUrl }}
    {{- .Values.global.agentApiUrl }}
  {{- else if eq (include "flightctl.getServiceExposeMethod" .) "nodePort" }}
    {{- printf "https://%s:%v" $hostname .Values.dev.nodePorts.agent }}
  {{- else if and (eq (include "flightctl.getServiceExposeMethod" .) "gateway") (not (eq (int .Values.global.gateway.ports.tls) 443)) }}
    {{- printf "https://%s:%v" $hostname .Values.global.gateway.ports.tls }}
  {{- else }}
    {{- printf "https://%s" $hostname }}
  {{- end }}
{{- end }}

{{- /*
Get the hostname the CLI derives for a service from the API URL. The CLI
replaces the api prefix of the first label, which is followed either by a dot
or, for single-level hostnames such as api-rhem.example.com, by a hyphen. It
only does so for an API served at the root of its host: a base path means one
host serves every service, so the service keeps that host.
Usage: {{- include "flightctl.getApiDerivedHost" (dict "url" .Values.global.apiUrl "service" "remote-access") }}
*/}}
{{- define "flightctl.getApiDerivedHost" }}
  {{- $url := urlParse .url }}
  {{- if and (has (regexFind ":[0-9]+$" $url.host) (list "" ":443" ":80")) (has $url.path (list "" "/")) }}
    {{- regexReplaceAll "^api([.-])" $url.hostname (printf "%s${1}" .service) }}
  {{- else }}
    {{- $url.hostname }}
  {{- end }}
{{- end }}

{{- define "flightctl.getOidcAuthorityUrl" }}
  {{- if .Values.global.auth.oidc.externalOidcAuthority }}
    {{- printf .Values.global.auth.oidc.externalOidcAuthority }}
  {{- else if .Values.global.auth.oidc.issuer }}
    {{- printf .Values.global.auth.oidc.issuer }}
  {{- else }}
    {{- include "flightctl.getApiUrl" . }}
  {{- end }}
{{- end }}

{{- /*
Get the effective auth type with auto-detection:
- Auto-detects OpenShift and sets type to "openshift" if not explicitly set
- Falls back to k8s if no auth type specified and not on OpenShift
Usage: {{- $authType := include "flightctl.getEffectiveAuthType" . }}
*/}}
{{- define "flightctl.getEffectiveAuthType" }}
  {{- if .Values.global.auth.type }}
    {{- print .Values.global.auth.type }}
  {{- else }}
    {{- /* Auto-detect: if on OpenShift, use openshift auth, otherwise k8s */}}
    {{- if eq (include "flightctl.enableOpenShiftExtensions" .) "true" }}
      {{- print "openshift" }}
    {{- else }}
      {{- print "k8s" }}
    {{- end }}
  {{- end }}
{{- end }}


{{- define "flightctl.getInternalCliArtifactsUrl" }}
  {{- print "http://flightctl-cli-artifacts:8090"}}
{{- end }}

{{- define "flightctl.getInternalRemoteAccessUrl" }}
  {{- print "https://flightctl-remote-access:3444"}}
{{- end }}

{{- define "flightctl.getCliArtifactsUrl" }}
  {{- $baseDomain := (include "flightctl.getBaseDomain" . )}}
  {{- $hostname := (include "flightctl.getHostname" (dict "root" . "component" "cliArtifacts")) }}
  {{- $scheme := (include "flightctl.getHttpScheme" . )}}
  {{- $exposeMethod := (include "flightctl.getServiceExposeMethod" . )}}
  {{- if .Values.global.cliArtifactsUrl }}
    {{- .Values.global.cliArtifactsUrl }}
  {{- else if eq $exposeMethod "nodePort" }}
    {{- printf "%s://%s:%v" $scheme $baseDomain .Values.dev.nodePorts.cliArtifacts }}
  {{- else if eq $exposeMethod "gateway" }}
    {{- if and (eq $scheme "http") (not (eq (int .Values.global.gateway.ports.http) 80))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.http }}
    {{- else if and (eq $scheme "https") (not (eq (int .Values.global.gateway.ports.tls) 443))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.tls }}
    {{- else }}
      {{- printf "%s://%s" $scheme $hostname }}
    {{- end }}
  {{- else }}
    {{- printf "%s://%s" $scheme $hostname }}
  {{- end }}
{{- end }}

{{- define "flightctl.getInternalAlertManagerProxyUrl" }}
  {{- print "https://flightctl-alertmanager-proxy:8443"}}
{{- end }}

{{- define "flightctl.getAlertManagerProxyUrl" }}
  {{- $hostname := (include "flightctl.getHostname" (dict "root" . "component" "alertmanagerProxy")) }}
  {{- $scheme := (include "flightctl.getHttpScheme" . )}}
  {{- $exposeMethod := (include "flightctl.getServiceExposeMethod" . )}}
  {{- if eq $exposeMethod "nodePort" }}
    {{- printf "https://flightctl-alertmanager-proxy:8443" }}
  {{- else if eq $exposeMethod "gateway" }}
    {{- if and (eq $scheme "http") (not (eq (int .Values.global.gateway.ports.http) 80))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.http }}
    {{- else if and (eq $scheme "https") (not (eq (int .Values.global.gateway.ports.tls) 443))}}
      {{- printf "%s://%s:%v" $scheme $hostname .Values.global.gateway.ports.tls }}
    {{- else }}
      {{- printf "%s://%s" $scheme $hostname }}
    {{- end }}
  {{- else }}
    {{- printf "%s://%s" $scheme $hostname }}
  {{- end }}
{{- end }}


{{- define "flightctl.getInternalImagebuilderApiUrl" }}
  {{- print "https://flightctl-imagebuilder-api:8445"}}
{{- end }}

{{/*
Generates a random alphanumeric password in the format xxxxx-xxxxx-xxxxx-xxxxx.
*/}}
{{- define "flightctl.generatePassword" }}
{{- $password := (randAlphaNum 20) }}
{{- $pass := printf "%s-%s-%s-%s" (substr 0 5 $password) (substr 5 10 $password) (substr 10 15 $password) (substr 15 20 $password) }}
{{- print ($pass | b64enc) }}
{{- end }}

{{/*
Database hostname helper.
Returns the database hostname, either from values or the default cluster service name.
*/}}
{{- define "flightctl.dbHostname" }}
{{- if eq .Values.db.type "external" }}
  {{- .Values.db.external.hostname }}
{{- else }}
  {{- printf "flightctl-db.%s.svc.cluster.local" (default .Release.Namespace .Values.global.internalNamespace) }}
{{- end }}
{{- end }}

{{/*
Database port helper.
Returns the database port, either from values or the default cluster service port.
*/}}
{{- define "flightctl.dbPort" }}
{{- if eq .Values.db.type "external" }}
  {{- .Values.db.external.port }}
{{- else }}
  {{- 5432 }}
{{- end }}
{{- end }}

{{/*
Database wait init container template.
Usage: {{- include "flightctl.databaseWaitInitContainer" (dict "context" .) | nindent 6 }}
Parameters:
- context: The root template context (.)
- userType: "app" (default), "migration", or "admin" (determines which secret to use)
- timeout: Optional timeout in seconds (default: 180)
- sleep: Optional sleep interval in seconds (default: 2)
- connectionTimeout: Optional connection timeout in seconds (default: 3)
*/}}
{{- define "flightctl.databaseWaitInitContainer" }}
{{- $context := .context }}
{{- $userType := .userType | default "app" }}
{{- $timeout := .timeout | default $context.Values.dbSetup.wait.timeout | default 60 | int }}
{{- $sleep := .sleep | default $context.Values.dbSetup.wait.sleep | default 2 | int }}
{{- $connectionTimeout := .connectionTimeout | default $context.Values.dbSetup.wait.connectionTimeout | default 3 | int }}
- name: wait-for-database-{{ $userType }}
  image: "{{ $context.Values.dbSetup.image.image }}:{{ default $context.Chart.AppVersion $context.Values.dbSetup.image.tag }}"
  imagePullPolicy: {{ default $context.Values.global.imagePullPolicy $context.Values.dbSetup.image.pullPolicy }}
  command:
  - /app/deploy/scripts/wait-for-database.sh
  {{- if ne $timeout 60 }}
  - "--timeout={{ $timeout }}"
  {{- end }}
  {{- if ne $sleep 2 }}
  - "--sleep={{ $sleep }}"
  {{- end }}
  {{- if ne $connectionTimeout 3 }}
  - "--connection-timeout={{ $connectionTimeout }}"
  {{- end }}
  env:
  - name: DB_USER_TYPE
    value: "{{ $userType }}"
  - name: DB_HOST
    value: "{{ include "flightctl.dbHostname" $context }}"
  - name: DB_PORT
    value: "{{ include "flightctl.dbPort" $context }}"
  - name: DB_NAME
    value: "{{ $context.Values.db.name }}"
  {{- if eq $userType "app" }}
  - name: DB_USER
    valueFrom:
      secretKeyRef:
        name: {{ include "flightctl.dbAppUserSecret" $context }}
        key: user
  - name: DB_PASSWORD
    valueFrom:
      secretKeyRef:
        name: {{ include "flightctl.dbAppUserSecret" $context }}
        key: userPassword
  {{- else if eq $userType "migration" }}
  - name: DB_USER
    valueFrom:
      secretKeyRef:
        name: {{ include "flightctl.dbMigrationUserSecret" $context }}
        key: migrationUser
  - name: DB_PASSWORD
    valueFrom:
      secretKeyRef:
        name: {{ include "flightctl.dbMigrationUserSecret" $context }}
        key: migrationPassword
  {{- else if eq $userType "admin" }}
  - name: DB_USER
    valueFrom:
      secretKeyRef:
        name: {{ default "flightctl-db-admin-secret" $context.Values.db.builtin.masterUserSecretName }}
        key: masterUser
  - name: DB_PASSWORD
    valueFrom:
      secretKeyRef:
        name: {{ default "flightctl-db-admin-secret" $context.Values.db.builtin.masterUserSecretName }}
        key: masterPassword
  {{- else }}
  {{- fail (printf "Invalid userType '%s'. Must be one of: app, migration, admin" $userType) }}
  {{- end }}
  {{- if eq $context.Values.db.type "external" }}
  {{- if $context.Values.db.external.sslmode }}
  - name: DB_SSL_MODE
    value: "{{ $context.Values.db.external.sslmode }}"
  {{- end }}
  {{- if $context.Values.db.external.tlsSecretName }}
  - name: DB_SSL_CERT
    value: /etc/ssl/postgres/client-cert.pem
  - name: DB_SSL_KEY
    value: /etc/ssl/postgres/client-key.pem
  {{- end }}
  {{- if $context.Values.db.external.tlsConfigMapName }}
  - name: DB_SSL_ROOT_CERT
    value: /etc/ssl/postgres/ca-cert.pem
  {{- end }}
  {{- end }}
  volumeMounts:
  {{- include "flightctl.dbSslVolumeMounts" $context | nindent 2 }}
{{- end }}

{{/*
Migration wait init container template.
Waits for database migration job to complete before starting the main container.
Usage: {{- include "flightctl.migrationWaitInitContainer" (dict "context" .) | nindent 6 }}
Parameters:
- context: The root template context (.)
- timeout: Optional timeout in seconds (default: 600)
*/}}
{{- define "flightctl.migrationWaitInitContainer" }}
{{- $ctx := .context }}
{{- $timeout := .timeout | default 600 | int }}
- name: wait-for-migration
  image: "{{ $ctx.Values.clusterCli.image.image }}:{{ $ctx.Values.clusterCli.image.tag }}"
  imagePullPolicy: {{ default $ctx.Values.global.imagePullPolicy $ctx.Values.clusterCli.image.pullPolicy }}
  command:
  - /bin/bash
  - -c
  - |
    set -euo pipefail

    LABEL_SELECTOR="flightctl.service=flightctl-db-migration,flightctl.io/migration-revision={{ $ctx.Release.Revision }}"
    TIMEOUT={{ $timeout }}
    NS="{{ default $ctx.Release.Namespace $ctx.Values.global.internalNamespace }}"

    echo "Waiting for migration job with labels: $LABEL_SELECTOR (timeout ${TIMEOUT}s)"
    start=$(date +%s)

    while true; do
      elapsed=$(( $(date +%s) - start ))

      if [ $elapsed -ge $TIMEOUT ]; then
        echo "Timeout waiting for migration job after ${TIMEOUT}s"
        exit 1
      fi

      # Find job by label selector
      JOB=$(kubectl get jobs -n "$NS" -l "$LABEL_SELECTOR" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
      
      # Check if job exists
      if [ -n "$JOB" ]; then
        # Check for parallel execution (dangerous even with idempotent migrations)
        parallelism=$(kubectl get job "$JOB" -n "$NS" -o jsonpath='{.spec.parallelism}' 2>/dev/null || echo 1)
        if (( parallelism > 1 )); then
            echo "ERROR: Migration job has spec.parallelism=$parallelism (must be 1)"
            echo "Database migrations must not run in parallel due to race condition risks"
            exit 1
        fi

        succeeded=$(kubectl get job "$JOB" -n "$NS" -o jsonpath='{.status.succeeded}' 2>/dev/null || echo 0)
        failed=$(kubectl get job "$JOB" -n "$NS" -o jsonpath='{.status.failed}' 2>/dev/null || echo 0)

        if (( succeeded > 0 )); then
            # The 'greater than 1' scenario would only occur if the job spec.completions is set to more than 1
            if (( succeeded > 1 )); then
                echo "Warning: Migration job completed $succeeded times (expected 1). Ensure spec.completions is set to 1."
            fi
            echo "Migration job $JOB completed successfully"
            exit 0
        elif (( failed > 0 )); then
            echo "Migration job $JOB failed"
            exit 1
        else
            echo "Migration job $JOB is still running..."
        fi
      else
        # Job not found - could be not created yet, RBAC issue, or other problem
        echo "Migration job not found yet, waiting..."
      fi

      sleep 5
    done
{{- end }}

{{/*
API wait init container template.
Waits for the flightctl-api service to respond on its readiness endpoint before starting the main container.
Usage: {{- include "flightctl.apiWaitInitContainer" (dict "context" .) | nindent 6 }}
Parameters:
- context: The root template context (.)
- timeout: Optional timeout in seconds (default: 300)
*/}}
{{- define "flightctl.apiWaitInitContainer" }}
{{- $ctx := .context }}
{{- $timeout := .timeout | default 300 | int }}
- name: wait-for-api
  image: "{{ $ctx.Values.clusterCli.image.image }}:{{ $ctx.Values.clusterCli.image.tag }}"
  imagePullPolicy: {{ default $ctx.Values.global.imagePullPolicy $ctx.Values.clusterCli.image.pullPolicy }}
  command:
  - /bin/bash
  - -c
  - |
    set -euo pipefail

    API_URL="https://flightctl-api.{{ $ctx.Release.Namespace }}.svc:3443/readyz"
    TIMEOUT={{ $timeout }}

    echo "Waiting for API at $API_URL (timeout ${TIMEOUT}s)"
    start=$(date +%s)

    while true; do
      elapsed=$(( $(date +%s) - start ))

      if [ $elapsed -ge $TIMEOUT ]; then
        echo "Timeout waiting for API after ${TIMEOUT}s"
        exit 1
      fi

      HTTP_CODE=$(curl -sk --max-time 5 -o /dev/null -w "%{http_code}" "$API_URL" || true)
      if [ "$HTTP_CODE" = "200" ]; then
        echo "API is ready"
        exit 0
      fi

      echo "API not ready yet (HTTP $HTTP_CODE, ${elapsed}s elapsed), retrying in 5s..."
      sleep 5
    done
{{- end }}

{{- /*
SSL certificate volume mounts for database connections.
Usage: {{- include "flightctl.dbSslVolumeMounts" . | nindent X }}
*/}}
{{- define "flightctl.dbSslVolumeMounts" -}}
{{- if and (eq .Values.db.type "external") (or .Values.db.external.tlsConfigMapName .Values.db.external.tlsSecretName) }}
- name: postgres-ssl-certs
  mountPath: /etc/ssl/postgres
  readOnly: true
{{- end }}
{{- end }}

{{- /*
SSL certificate volumes for database connections.
Usage: {{- include "flightctl.dbSslVolumes" . | nindent X }}
*/}}
{{- define "flightctl.dbSslVolumes" -}}
{{- if and (eq .Values.db.type "external") (or .Values.db.external.tlsConfigMapName .Values.db.external.tlsSecretName) }}
- name: postgres-ssl-certs
  projected:
    sources:
    {{- if .Values.db.external.tlsConfigMapName }}
    - configMap:
        name: {{ .Values.db.external.tlsConfigMapName }}
        items:
        - key: ca-cert.pem
          path: ca-cert.pem
          mode: 0444
    {{- end }}
    {{- if .Values.db.external.tlsSecretName }}
    - secret:
        name: {{ .Values.db.external.tlsSecretName }}
        items:
        - key: client-cert.pem
          path: client-cert.pem
          mode: 0444
        - key: client-key.pem
          path: client-key.pem
          mode: 0400
    {{- end }}
{{- end }}
{{- end }}

{{- /*
CA certificate volume mount for the Trustify vulnerability backend.
Usage: {{- include "flightctl.vulnerabilityTrustifyCaVolumeMounts" . | nindent X }}
*/}}
{{- define "flightctl.vulnerabilityTrustifyCaVolumeMounts" -}}
{{- $vuln := default dict .Values.vulnerabilityReporting }}
{{- $trustify := default dict $vuln.trustify }}
{{- if and (default false $vuln.enabled) $trustify.caCertConfigMapName }}
- name: vuln-trustify-ca
  mountPath: /etc/ssl/vulnerability/trustify
  readOnly: true
{{- end }}
{{- end }}

{{- /*
CA certificate volume for the Trustify vulnerability backend.
Usage: {{- include "flightctl.vulnerabilityTrustifyCaVolumes" . | nindent X }}
*/}}
{{- define "flightctl.vulnerabilityTrustifyCaVolumes" -}}
{{- $vuln := default dict .Values.vulnerabilityReporting }}
{{- $trustify := default dict $vuln.trustify }}
{{- if and (default false $vuln.enabled) $trustify.caCertConfigMapName }}
- name: vuln-trustify-ca
  configMap:
    name: {{ $trustify.caCertConfigMapName }}
    items:
    - key: ca-cert.pem
      path: ca-cert.pem
      mode: 0444
{{- end }}
{{- end }}

{{- /*
CA certificate volume mount for the Quay vulnerability backend.
Usage: {{- include "flightctl.vulnerabilityQuayCaVolumeMounts" . | nindent X }}
*/}}
{{- define "flightctl.vulnerabilityQuayCaVolumeMounts" -}}
{{- $vuln := default dict .Values.vulnerabilityReporting }}
{{- $quay := default dict $vuln.quay }}
{{- if and (default false $vuln.enabled) $quay.caCertConfigMapName }}
- name: vuln-quay-ca
  mountPath: /etc/ssl/vulnerability/quay
  readOnly: true
{{- end }}
{{- end }}

{{- /*
CA certificate volume for the Quay vulnerability backend.
Usage: {{- include "flightctl.vulnerabilityQuayCaVolumes" . | nindent X }}
*/}}
{{- define "flightctl.vulnerabilityQuayCaVolumes" -}}
{{- $vuln := default dict .Values.vulnerabilityReporting }}
{{- $quay := default dict $vuln.quay }}
{{- if and (default false $vuln.enabled) $quay.caCertConfigMapName }}
- name: vuln-quay-ca
  configMap:
    name: {{ $quay.caCertConfigMapName }}
    items:
    - key: ca-cert.pem
      path: ca-cert.pem
      mode: 0444
{{- end }}
{{- end }}

{{- define "flightctl.dbAppUserSecret" -}}
{{- if eq .Values.db.type "external" }}
  {{- .Values.db.external.applicationUserSecretName }}
{{- else }}
  {{- default "flightctl-db-app-secret" .Values.db.builtin.applicationUserSecretName }}
{{- end }}
{{- end }}

{{- define "flightctl.dbMigrationUserSecret" -}}
{{- if eq .Values.db.type "external" }}
  {{- .Values.db.external.migrationUserSecretName }}
{{- else }}
  {{- default "flightctl-db-migration-secret" .Values.db.builtin.migrationUserSecretName }}
{{- end }}
{{- end }}

{{- /*
Determine whether to use externalCertificate on edge-terminated routes.
Returns: "true" or "false"
- "auto" (default): use the synchronous builtin certificate on install and
  upgrade; for asynchronous certificates, wait until the generated Secret
  exists or preserve the existing Route behavior.
- "true": always use
- "false": never use
Usage: {{- $useExtCert := include "flightctl.useRouteExternalCertificate" (dict "root" . "routeName" "flightctl-ui" "secretName" "flightctl-ui-server-tls") }}
*/}}
{{- define "flightctl.useRouteExternalCertificate" }}
  {{- $root := .root }}
  {{- $routeName := .routeName }}
  {{- $secretName := .secretName }}
  {{- $val := $root.Values.global.routeExternalCertificate | default "auto" | toString }}
  {{- $existingRoute := dict }}
  {{- $existingSecret := dict }}
  {{- $existingRouteUsesExternalCertificate := false }}
  {{- if ne $val "false" }}
    {{- $existingRoute = lookup "route.openshift.io/v1" "Route" $root.Release.Namespace $routeName }}
    {{- $existingSecret = lookup "v1" "Secret" $root.Release.Namespace $secretName }}
    {{- $existingRouteUsesExternalCertificate = and $existingRoute $existingRoute.spec $existingRoute.spec.tls (hasKey $existingRoute.spec.tls "externalCertificate") }}
  {{- end }}
  {{- $certificateMethod := include "flightctl.getCertificateGenerationMethod" $root }}
  {{- if eq $val "true" }}
    {{- if and (eq $certificateMethod "cert-manager") (not $existingSecret) (not $existingRouteUsesExternalCertificate) }}
      {{- print "false" }}
    {{- else }}
      {{- print "true" }}
    {{- end }}
  {{- else if eq $val "false" }}
    {{- print "false" }}
  {{- else }}
    {{- if $existingRouteUsesExternalCertificate }}
      {{- print "true" }}
    {{- else if $existingSecret }}
      {{- print "true" }}
    {{- else if eq (include "flightctl.getCertificateGenerationMethod" $root) "builtin" }}
      {{- print "true" }}
    {{- else }}
      {{- print "false" }}
    {{- end }}
  {{- end }}
{{- end }}

{{- /*
Determine the effective certificate generation method.
Returns: "false", "cert-manager", or "builtin"
Usage: {{- $certMethod := include "flightctl.getCertificateGenerationMethod" . }}
*/}}
{{- define "flightctl.getCertificateGenerationMethod" }}
  {{- $method := .Values.global.generateCertificates | toString }}
  {{- if eq $method "auto" }}
    {{- if .Capabilities.APIVersions.Has "cert-manager.io/v1/Certificate" }}
      {{- print "cert-manager" }}
    {{- else }}
      {{- print "builtin" }}
    {{- end }}
  {{- else }}
    {{- print $method }}
  {{- end }}
{{- end }}

{{- /*
Validate that URL override hosts are not IPv4 literals when using cert-manager.
cert-manager Certificate resources use dnsNames which do not support IP
addresses; the builtin certificate generator handles IP SANs itself.
Must be called once from a template that always renders when cert-manager is
the active certificate method.
*/}}
{{- define "flightctl.validateCertManagerUrlHosts" }}
  {{- $certMethod := include "flightctl.getCertificateGenerationMethod" . }}
  {{- if eq $certMethod "cert-manager" }}
    {{- range $key := list "uiUrl" "apiUrl" "agentApiUrl" "cliArtifactsUrl" }}
      {{- $url := index $.Values.global $key | default "" | toString }}
      {{- if $url }}
        {{- $host := (urlParse $url).hostname }}
        {{- if regexMatch "^[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+$" $host }}
          {{- fail (printf "global.%s contains an IPv4 address (%s) which is not supported with cert-manager certificates. Use a hostname instead; see the installation guide for details." $key $host) }}
        {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
{{- end }}

{{- /*
Get DNS SANs for flightctl-api server certificate
Usage: {{- $result := include "flightctl.getApiServerDNSSans" . | fromJson }}{{ $apiServerDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getApiServerDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "api")) }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "agentApi")) }}
  {{- with .Values.global.apiUrl }}
    {{- $sans = append $sans (urlParse .).hostname }}
  {{- end }}
  {{- with .Values.global.agentApiUrl }}
    {{- $sans = append $sans (urlParse .).hostname }}
  {{- end }}
  {{- $sans = append $sans "flightctl-api" }}
  {{- $sans = append $sans (printf "flightctl-api.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-api.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" (uniq $sans) | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for telemetry-gateway server certificate
Usage: {{- $result := include "flightctl.getTelemetryGatewayDNSSans" . | fromJson }}{{ $telemetryGatewayDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getTelemetryGatewayDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "telemetry")) }}
  {{- $sans = append $sans "flightctl-telemetry-gateway" }}
  {{- $sans = append $sans (printf "flightctl-telemetry-gateway.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-telemetry-gateway.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" $sans | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for alertmanager-proxy server certificate
Usage: {{- $result := include "flightctl.getAlertmanagerProxyDNSSans" . | fromJson }}{{ $alertmanagerProxyDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getAlertmanagerProxyDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "alertmanagerProxy")) }}
  {{- $sans = append $sans "flightctl-alertmanager-proxy" }}
  {{- $sans = append $sans (printf "flightctl-alertmanager-proxy.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-alertmanager-proxy.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" $sans | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for UI server certificate
Usage: {{- $result := include "flightctl.getUiDNSSans" . | fromJson }}{{ $uiDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getUiDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "ui")) }}
  {{- with .Values.global.uiUrl }}
    {{- $sans = append $sans (urlParse .).hostname }}
  {{- end }}
  {{- $sans = append $sans "flightctl-ui" }}
  {{- $sans = append $sans (printf "flightctl-ui.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-ui.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" (uniq $sans) | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for CLI artifacts server certificate
Usage: {{- $result := include "flightctl.getCliArtifactsDNSSans" . | fromJson }}{{ $cliArtifactsDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getCliArtifactsDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "cliArtifacts")) }}
  {{- with .Values.global.cliArtifactsUrl }}
    {{- $sans = append $sans (urlParse .).hostname }}
  {{- end }}
  {{- $sans = append $sans "flightctl-cli-artifacts" }}
  {{- $sans = append $sans (printf "flightctl-cli-artifacts.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-cli-artifacts.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" (uniq $sans) | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for imagebuilder-api server certificate
Usage: {{- $result := include "flightctl.getImagebuilderApiDNSSans" . | fromJson }}{{ $imagebuilderApiDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getImagebuilderApiDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "imagebuilderApi")) }}
  {{- with .Values.global.apiUrl }}
    {{- $sans = append $sans (include "flightctl.getApiDerivedHost" (dict "url" . "service" "imagebuilder-api")) }}
  {{- end }}
  {{- $sans = append $sans "flightctl-imagebuilder-api" }}
  {{- $sans = append $sans (printf "flightctl-imagebuilder-api.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-imagebuilder-api.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" (uniq $sans) | toJson -}}
{{- end }}

{{- /*
Get DNS SANs for remote-access agent server certificate
Usage: {{- $result := include "flightctl.getRemoteAccessDNSSans" . | fromJson }}{{ $remoteAccessDNSSans := $result.sans }}
*/}}
{{- define "flightctl.getRemoteAccessDNSSans" }}
  {{- $sans := list }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "remoteAccess")) }}
  {{- $sans = append $sans (include "flightctl.getHostname" (dict "root" . "component" "agentRemoteAccess")) }}
  {{- with .Values.global.apiUrl }}
    {{- $sans = append $sans (include "flightctl.getApiDerivedHost" (dict "url" . "service" "remote-access")) }}
  {{- end }}
  {{- with .Values.global.agentApiUrl }}
    {{- $sans = append $sans (regexReplaceAll "^agent-api([.-])" (urlParse .).hostname "agent-remote-access${1}") }}
  {{- end }}
  {{- $sans = append $sans "flightctl-remote-access" }}
  {{- $sans = append $sans "flightctl-remote-access-agent" }}
  {{- $sans = append $sans (printf "flightctl-remote-access.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-remote-access-agent.%s" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-remote-access.%s.svc.cluster.local" .Release.Namespace) }}
  {{- $sans = append $sans (printf "flightctl-remote-access-agent.%s.svc.cluster.local" .Release.Namespace) }}
  {{- dict "sans" (uniq $sans) | toJson -}}
{{- end }}

{{- /*
Auth configuration block helper.
Outputs the auth configuration section for service config files.
Usage: {{- include "flightctl.authConfig" . | nindent 4 }}
*/}}
{{- define "flightctl.authConfig" }}
{{- $effectiveAuthType := include "flightctl.getEffectiveAuthType" . }}
{{- if not (eq $effectiveAuthType "none") }}
auth:
    insecureSkipTlsVerify: {{ .Values.global.auth.insecureSkipTlsVerify }}
    caCert: {{ include "flightctl.getAuthCaCrt" . | quote }}
    {{- if eq $effectiveAuthType "k8s" }}
    k8s:
        apiUrl: {{ .Values.global.auth.k8s.apiUrl }}
        rbacNs: {{ default .Release.Namespace .Values.global.auth.k8s.rbacNs }}
        roleSuffix: {{ .Release.Namespace }}
        {{- if .Values.global.auth.k8s.organizationNamePrefix }}
        organizationNamePrefix: {{ .Values.global.auth.k8s.organizationNamePrefix }}
        {{- end }}
    {{- else if eq $effectiveAuthType "openshift" }}
    openshift:
        clusterControlPlaneUrl: {{ default "https://kubernetes.default.svc" .Values.global.auth.openshift.clusterControlPlaneUrl }}
        authorizationUrl: {{ include "flightctl.getOpenShiftOAuthAuthorizationUrl" . }}
        tokenUrl: {{ include "flightctl.getOpenShiftOAuthTokenUrl" . }}
        issuer: {{ include "flightctl.getOpenShiftOAuthIssuer" . }}
        clientId: {{ include "flightctl.getOpenShiftOAuthClientId" . }}
        clientSecret: {{ include "flightctl.getOpenShiftOAuthClientSecret" . }}
        projectLabelFilter: {{ include "flightctl.getOpenShiftProjectLabelFilter" . | quote }}
        roleSuffix: {{ .Release.Namespace }}
        {{- if .Values.global.auth.openshift.organizationNamePrefix }}
        organizationNamePrefix: {{ .Values.global.auth.openshift.organizationNamePrefix }}
        {{- end }}
    {{- else if eq $effectiveAuthType "aap" }}
    aap:
        apiUrl: {{ .Values.global.auth.aap.apiUrl }}
        externalApiUrl: {{ .Values.global.auth.aap.externalApiUrl }}
        {{- if .Values.global.auth.aap.authorizationUrl }}
        authorizationUrl: {{ .Values.global.auth.aap.authorizationUrl }}
        {{- end }}
        {{- if .Values.global.auth.aap.tokenUrl }}
        tokenUrl: {{ .Values.global.auth.aap.tokenUrl }}
        {{- end }}
        {{- if .Values.global.auth.aap.clientId }}
        clientId: {{ .Values.global.auth.aap.clientId }}
        {{- end }}
        {{- if .Values.global.auth.aap.clientSecret }}
        clientSecret: {{ .Values.global.auth.aap.clientSecret }}
        {{- end }}
        enabled: {{ .Values.global.auth.aap.enabled }}
        {{- if .Values.global.auth.aap.scopes }}
        scopes: {{ .Values.global.auth.aap.scopes | toYaml | nindent 12 }}
        {{- end }}
        {{- if .Values.global.auth.aap.organizationNamePrefix }}
        organizationNamePrefix: {{ .Values.global.auth.aap.organizationNamePrefix }}
        {{- end }}
    {{- if .Values.global.auth.aap.identityCacheTTL }}
    aapIdentityCacheTTL: {{ .Values.global.auth.aap.identityCacheTTL | quote }}
    {{- end }}
    {{- else }}
    oidc:
        prompt: {{ if eq .Values.global.auth.oidc.prompt nil }}"select_account"{{ else }}{{ .Values.global.auth.oidc.prompt | quote }}{{ end }}
        oidcAuthority: {{ .Values.global.auth.oidc.issuer }}
        clientId: {{ .Values.global.auth.oidc.clientId }}
        {{- if .Values.global.auth.oidc.clientSecret }}
        clientSecret: {{ .Values.global.auth.oidc.clientSecret }}
        {{- end }}
        {{- if .Values.global.auth.oidc.enabled }}
        enabled: {{ .Values.global.auth.oidc.enabled }}
        {{- end }}
        issuer: {{ .Values.global.auth.oidc.issuer }}
        externalOidcAuthority: {{ include "flightctl.getOidcAuthorityUrl" . }}
        {{- if .Values.global.auth.oidc.scopes }}
        scopes: {{ .Values.global.auth.oidc.scopes | toYaml | nindent 12 }}
        {{- end }}
        {{- if .Values.global.auth.oidc.organizationAssignment }}
        organizationAssignment: {{ .Values.global.auth.oidc.organizationAssignment | toYaml | nindent 12 }}
        {{- end }}
        {{- if .Values.global.auth.oidc.usernameClaim }}
        usernameClaim: {{ .Values.global.auth.oidc.usernameClaim | toYaml | nindent 12 }}
        {{- end }}
        {{- if .Values.global.auth.oidc.roleAssignment }}
        roleAssignment: {{ .Values.global.auth.oidc.roleAssignment | toYaml | nindent 12 }}
        {{- end }}
    {{- end }}
{{- end }}
{{- end }}

{{- define "flightctl.getAuthCaCrt" }}
  {{- $caCrt := "" }}
  {{- if .Values.global.auth.caCert }}
    {{- $caCrt = .Values.global.auth.caCert }}
  {{- else }}
    {{- $isOpenShift := (include "flightctl.enableOpenShiftExtensions" . )}}
    {{- if eq $isOpenShift "true"}}
      {{- /* For OpenShift deployments, try to lookup the ingress CA cert */}}
      {{- $authType := include "flightctl.getEffectiveAuthType" . }}
      {{- if eq $authType "openshift" }}
        {{- $ingressCM := (lookup "v1" "ConfigMap" "openshift-config-managed" "default-ingress-cert") }}
        {{- if and $ingressCM (index $ingressCM.data "ca-bundle.crt") }}
          {{- $caCrt = index $ingressCM.data "ca-bundle.crt" }}
        {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
  {{- $caCrt }}
{{- end }}

{{- /*
Ensure image names are OS-qualified for backward compatibility during helm upgrades.
This helper migrates non-OS-qualified image names (from main branch) to OS-qualified names (PR branch).
For example: quay.io/flightctl/flightctl-api -> quay.io/flightctl/flightctl-api-el9

Usage: {{ include "flightctl.ensureOsQualifiedImage" (dict "root" . "imageName" .Values.api.image.image) }}
*/}}
{{- define "flightctl.ensureOsQualifiedImage" -}}
  {{- $root := .root -}}
  {{- $imageName := .imageName -}}

  {{- /* Apply only for upgrades */ -}}
  {{- if $root.Release.IsUpgrade -}}
    {{- if hasPrefix "quay.io/flightctl/" $imageName -}}
      {{- if not (or (hasSuffix "-el9" $imageName) (hasSuffix "-el10" $imageName)) -}}
        {{- $imageName = printf "%s-el9" $imageName -}}
      {{- end -}}
    {{- else if hasPrefix "registry.redhat.io/rhem/" $imageName -}}
      {{- if not (or (hasSuffix "-rhel9" $imageName) (hasSuffix "-rhel10" $imageName)) -}}
        {{- $imageName = printf "%s-rhel9" $imageName -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}

  {{- $imageName -}}
{{- end -}}

{{- /*
Render optional profiling (pprof / pyroscope) from .Values.dev.profiling.
Usage: {{ include "flightctl.profiling" . | nindent 4 }}
*/}}
{{- define "flightctl.profiling" -}}
{{- $p := default dict (default dict .Values.dev).profiling -}}
{{- $pprof := default dict $p.pprof -}}
{{- $pyroscope := default dict $p.pyroscope -}}
{{- if or (default false $pprof.enabled) (default false $pyroscope.enabled) }}
profiling:
{{- if default false $pprof.enabled }}
    pprof:
        enabled: true
{{- if $pprof.port }}
        port: {{ $pprof.port }}
{{- end }}
{{- end }}
{{- if default false $pyroscope.enabled }}
    pyroscope:
        enabled: true
        serverAddress: {{ $pyroscope.serverAddress }}
{{- if $pyroscope.applicationName }}
        applicationName: {{ $pyroscope.applicationName }}
{{- end }}
{{- if $pyroscope.basicAuthUser }}
        basicAuthUser: {{ $pyroscope.basicAuthUser }}
{{- end }}
{{- if $pyroscope.basicAuthPassword }}
        basicAuthPassword: {{ $pyroscope.basicAuthPassword }}
{{- end }}
{{- if $pyroscope.tenantID }}
        tenantID: {{ $pyroscope.tenantID }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{- /*
Render encryption-at-rest config from .Values.encryption.
Usage: {{ include "flightctl.encryptionConfig" . | nindent 4 }}
*/}}
{{- define "flightctl.encryptionConfig" -}}
{{- $enc := .Values.encryption | default dict -}}
{{- $keys := $enc.keys | default list -}}
{{- if or $keys $enc.activeKeyID -}}
encryption:
    activeKeyID: {{ $enc.activeKeyID | default "default" | quote }}
    keys:
    {{- range $keys }}
        - id: {{ .id | quote }}
          path: {{ printf "/root/.flightctl/encryption/%s" .file | quote }}
    {{- end }}
{{- end }}
{{- end -}}


{{- define "flightctl.firmwareUpdaterCatalogConfig" -}}
{{- if .Values.global.firmwareUpdaterCatalog.configMapName -}}
firmwareUpdaterCatalogFile: /etc/flightctl/firmware/updaters.yaml
{{- end -}}
{{- end -}}

{{- define "flightctl.firmwareUpdaterCatalogMount" -}}
{{- if .Values.global.firmwareUpdaterCatalog.configMapName -}}
- name: firmware-updater-catalog
  mountPath: /etc/flightctl/firmware
  readOnly: true
{{- end -}}
{{- end -}}

{{- define "flightctl.firmwareUpdaterCatalogVolume" -}}
{{- if .Values.global.firmwareUpdaterCatalog.configMapName -}}
- name: firmware-updater-catalog
  configMap:
    name: {{ .Values.global.firmwareUpdaterCatalog.configMapName | quote }}
    items:
      - key: {{ .Values.global.firmwareUpdaterCatalog.key | quote }}
        path: updaters.yaml
{{- end -}}
{{- end -}}
