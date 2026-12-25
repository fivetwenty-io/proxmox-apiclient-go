// Command pvegen generates typed Go bindings for the Proxmox VE REST API.
//
// Input:  _data/apidoc.json — recursive endpoint tree extracted from the
//
//	upstream PVE api-viewer JS bundle.
//
// Output: pkg/api/<namespace>/<namespace>_gen.go — one file per
//
//	top-level namespace. Each file declares a Service interface, a
//	concrete service struct that wraps pkg/client.Client, and a
//	typed Go method per (path, HTTP-verb) tuple under that
//	namespace. Sibling file <namespace>_smoke_test.go (see
//	testgen.go) exercises every generated method — GET, POST, PUT,
//	and DELETE alike — over a single shared httptest server per
//	package: each endpoint gets a subtest that calls it with sample
//	path/param values and asserts the recorded request's method,
//	path, and required-parameter wire encoding, plus a handful of
//	per-verb subtests asserting that a 500 response surfaces as an
//	error.
//
// Invocation:
//
//	go run ./cmd/pvegen --spec _data/apidoc.json --out pkg/api
//
// The --namespace flag may be repeated to restrict emission to a
// subset of namespaces; when omitted, every top-level namespace found
// in the spec is emitted (subject to the namespaceOutputDir override
// table below for cases where a hand-written package already owns the
// canonical directory).
//
// Generation is deterministic: re-running with the same inputs produces
// byte-identical output. CI enforces this via `make verify-generated`.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// File permission constants used when creating directories and output files.
const (
	dirPerm  = 0o755
	filePerm = 0o644
)

// Schema type and identifier constants used throughout the generator.
const (
	schemaTypeObject  = "object"
	schemaTypeArray   = "array"
	schemaTypeString  = "string"
	schemaTypeInteger = "integer"
	schemaTypeNumber  = "number"
	schemaTypeBoolean = "boolean"
	schemaTypeNull    = "null"
	goTypeRawMessage  = "json.RawMessage"
	verbHTTPGet       = "GET"
	// keyNodesJournal is the "VERB /path" override key of the journal
	// endpoint, which every dialect overrides with journalLinesSchema.
	keyNodesJournal = "GET /nodes/{node}/journal"
	verbHTTPPost    = "POST"
	verbHTTPPut     = "PUT"
	verbHTTPDelete  = "DELETE"
	identifierRoot  = "Root"
	// methodPrefixGet is both the emitted Go method prefix for GET requests
	// on a dynamic-tail path (see goMethodBaseName) and the methodNameOverrides
	// value for GET /version.
	methodPrefixGet = "Get"
	// overrideGetVersion is the methodNameOverrides key for the version
	// endpoint's GET method, shared by all three dialects (pve, pbs, pdm).
	overrideGetVersion = "GET /version"
	// namespaceVersion is the one top-level spec namespace whose smoke test
	// emission emitNamespace deliberately skips (see the doc comment there).
	namespaceVersion = "version"
	// namespaceRoot is the namespace namespaceOf assigns to the bare "/"
	// path (the API directory index in the PBS spec).
	namespaceRoot = "root"
)

// Go type name constants returned by goTypeFor and consumed when
// constructing sample values for generated tests (see testgen.go).
const (
	goTypeString  = "string"
	goTypeInt64   = "int64"
	goTypeFloat64 = "float64"
	goTypeBool    = "bool"
)

// fieldValue is the "value" property name shared by several hand-authored
// returnsOverrides schema literals below (UpdateUsersToken's secret,
// pending-change items' current value) and by the tests that exercise them.
const fieldValue = "value"

// Sentinel errors for well-defined failure modes within the generator.
var (
	errEmptySpec       = errors.New("spec is empty")
	errNilSchema       = errors.New("nil schema")
	errMissingObjProps = errors.New("response schema missing object properties")
	errUnusedOverride  = errors.New("override matches no endpoint in the spec")
	errPatchTarget     = errors.New("property override needs an object returns schema")
	errPatchProperty   = errors.New("property override names a property the spec does not declare")
	errNoDiscriminator = errors.New("optional-discriminator entry names an endpoint whose parameters declare no type-property")
)

// indexedParamRe matches PVE spec param names of the form "word[n]" or
// "word[%d]". The captured group is the base name (e.g. "net" for "net[n]").
var indexedParamRe = regexp.MustCompile(`^([a-z][a-z0-9]*)(?:\[n\]|\[%d\])$`)

// dialectConfig captures the differences between the apidoc dialects
// the generator understands: "pve" (_data/apidoc.json → pkg/api),
// "pbs" (_data/pbs-apidoc.json → pkg/pbs), and "pdm"
// (_data/pdm-apidoc.json → pkg/pdm). All trees share the same
// node/schema shape; the dialect only controls naming overrides, which
// namespaces are emitted, and where smoke tests import the generated
// package from.
type dialectConfig struct {
	// pkgImportRoot is the module-relative root the generated smoke
	// tests import the package under test from ("pkg/api", "pkg/pbs",
	// or "pkg/pdm").
	pkgImportRoot string

	// methodNameOverrides pins the emitted Go method name for specific
	// "VERB /path" tuples where the default naming rule produces an
	// awkward identifier ("ListVersion", "CreatePull", ...).
	methodNameOverrides map[string]string

	// namespaceOutputDir overrides the on-disk directory for a top-level
	// spec namespace whose default name would clash with an existing
	// hand-written package. The map key is the path-prefix segment from
	// the spec; the value is the directory under --out and also the Go
	// package name. Keep this list short — every entry is a deviation
	// from the "namespace name == directory name" convention and needs a
	// note in design.md.
	namespaceOutputDir map[string]string

	// skipNamespaces drops entire top-level namespaces from emission.
	skipNamespaces map[string]bool

	// skipSmokeTests lists namespaces whose smoke test emission is
	// suppressed because hand-written tests already own the package.
	skipSmokeTests map[string]bool

	// returnsOverrides replaces a wrong "returns" schema
	// for specific "VERB /path" tuples where the upstream spec is wrong
	// (null or missing where data comes back, or the reverse). The
	// override schema is hand-authored to match the documented real
	// response shape and is substituted in at collectEndpoints, the
	// single choke point every downstream consumer (responseGoType,
	// renderObjectFields, isResponseEmptyOk, ...) reads endpt.Info.Returns
	// from.
	returnsOverrides map[string]*schema

	// returnsPropertyOverrides corrects individual properties of an
	// otherwise sound "returns" object schema for specific "VERB /path"
	// tuples where the upstream spec documents a type the server does
	// not send. The outer key is the endpoint, the inner key the
	// property name; the patch schema's Type, Items, and Properties
	// replace the spec's, while an empty Description or Optional is
	// inherited from the spec so the emitted doc comment and pointer-ness
	// still follow upstream. Applied after returnsOverrides.
	returnsPropertyOverrides map[string]map[string]*schema

	// optionalDiscriminators lists "VERB /path" tuples whose composite
	// parameter schema names a type-property discriminator the server
	// resolves on its own, so a caller need not send it. flattenComposite
	// forces the discriminator required everywhere else; for these
	// endpoints it keeps it optional instead. Only parameters are
	// affected. Every entry must name an endpoint whose parameters declare
	// a type-property, or collectEndpoints refuses to run.
	optionalDiscriminators map[string]bool
}

//nolint:gochecknoglobals // intentional package-level lookup table; consulted throughout emission
var dialects = map[string]*dialectConfig{
	"pve": {
		pkgImportRoot: "pkg/api",
		// The version package has hand-written tests that predate the
		// generator and depend on the shorter "Get" name. Keeping those
		// tests stable is cheaper than rewriting them.
		methodNameOverrides: map[string]string{
			overrideGetVersion: methodPrefixGet,
		},
		namespaceOutputDir: map[string]string{
			// /storage top-level endpoints (datacenter storage config)
			// live in pkg/api/clusterstorage. pkg/api/storage is owned by
			// hand-written nodes/{node}/storage helpers that predate the
			// generator.
			"storage": "clusterstorage",
		},
		skipNamespaces: map[string]bool{},
		// The version package has hand-written tests already and the
		// generated smoke test must not stomp on them.
		skipSmokeTests:           map[string]bool{namespaceVersion: true},
		returnsOverrides:         pveReturnsOverrides,
		returnsPropertyOverrides: pveReturnsPropertyOverrides,
		optionalDiscriminators:   pveOptionalDiscriminators,
	},
	"pbs": {
		pkgImportRoot: "pkg/pbs",
		methodNameOverrides: map[string]string{
			overrideGetVersion: methodPrefixGet,
			"GET /ping":        "Ping",
			"POST /pull":       "Pull",
			"POST /push":       "Push",
		},
		namespaceOutputDir: map[string]string{},
		skipNamespaces: map[string]bool{
			// "root" is the GET / directory index — not a usable API.
			namespaceRoot: true,
			// /backup and /reader are HTTP/2 protocol-upgrade endpoints
			// for the chunked backup stream (proxmox-backup-client
			// territory), not JSON API calls.
			"backup": true,
			"reader": true,
		},
		skipSmokeTests:   map[string]bool{},
		returnsOverrides: pbsReturnsOverrides,
	},
	"pdm": {
		pkgImportRoot: "pkg/pdm",
		methodNameOverrides: map[string]string{
			overrideGetVersion: methodPrefixGet,
			"GET /ping":        "Ping",
		},
		namespaceOutputDir: map[string]string{
			// "auto-install" contains a hyphen, which is not a legal Go
			// package name; emit as pkg/pdm/autoinstall.
			"auto-install": "autoinstall",
		},
		skipNamespaces: map[string]bool{
			// "root" is the GET / directory index — not a usable API.
			namespaceRoot: true,
		},
		skipSmokeTests:   map[string]bool{},
		returnsOverrides: pdmReturnsOverrides,
	},
}

// schemaOptional is the json.RawMessage encoding of "optional": 1, used
// when hand-authoring returnsOverrides schema literals below (see
// isOptional).
var schemaOptional = json.RawMessage("1") //nolint:gochecknoglobals // immutable literal reused across override schemas

// pendingItemsSchema mirrors PVE's GET /nodes/{node}/qemu/{vmid}/pending
// and GET /nodes/{node}/lxc/{vmid}/pending (identical shape for both guest
// types): an array of pending-change descriptors.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var pendingItemsSchema = &schema{
	Type: schemaTypeArray,
	Items: &schema{
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"key":      {Type: schemaTypeString},
			fieldValue: {Type: schemaTypeString, Optional: schemaOptional},
			"pending":  {Type: schemaTypeString, Optional: schemaOptional},
			"delete":   {Type: schemaTypeInteger, Optional: schemaOptional},
		},
	},
}

// taskLogLinesSchema mirrors PVE's GET /nodes/{node}/tasks/{upid}/log: an
// array of {n, t} log-line objects. Used below for the task logs of PBS, whose
// apidoc entry says null, and of PDM, whose entry documents the response
// envelope with a single line in place of the array.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var taskLogLinesSchema = &schema{
	Type: schemaTypeArray,
	Items: &schema{
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"n": {Type: schemaTypeInteger},
			"t": {Type: schemaTypeString},
		},
	},
}

// pveReturnsPropertyOverrides corrects response properties whose declared
// type in _data/apidoc.json is not what the PVE server sends. Consulted in
// collectEndpoints after returnsOverrides; see patchReturnsProperties.
//
//nolint:gochecknoglobals // hand-authored override table, mirrors the dialects map above
var pveReturnsPropertyOverrides = map[string]map[string]*schema{
	// GET /cluster/options documents every datacenter.cfg option as the
	// property string a caller writes with PUT, but the handler returns
	// the parsed configuration (pve-cluster's parse_datacenter_config):
	// eleven property-string options arrive as JSON objects keyed by their
	// sub-options, and registered-tags arrives split into an array. A
	// *string field would fail to decode any real cluster's response.
	// token-policy (PVE 9.3) goes through the same parse_property_string
	// call as ha and migration, so it arrives as an object of booleans
	// plus the integer max-lifetime.
	"GET /cluster/options": {
		"crs":             {Type: schemaTypeObject},
		"ha":              {Type: schemaTypeObject},
		"migration":       {Type: schemaTypeObject},
		"next-id":         {Type: schemaTypeObject},
		"notify":          {Type: schemaTypeObject},
		"replication":     {Type: schemaTypeObject},
		"tag-style":       {Type: schemaTypeObject},
		"token-policy":    {Type: schemaTypeObject},
		"u2f":             {Type: schemaTypeObject},
		"user-tag-access": {Type: schemaTypeObject},
		"webauthn":        {Type: schemaTypeObject},
		"registered-tags": {Type: schemaTypeArray, Items: &schema{Type: schemaTypeString}},
	},
}

// pveOptionalDiscriminators lists the PVE endpoints whose composite
// parameters name a discriminator the server fills in itself, so the
// flattened request keeps it optional (see
// dialectConfig.optionalDiscriminators). Every other composite endpoint,
// POST /storage and the HA rule endpoints included, keeps it required.
//
//nolint:gochecknoglobals // hand-authored override table, mirrors the dialects map above
var pveOptionalDiscriminators = map[string]bool{
	// pve-storage's update handler (src/PVE/API2/Storage/Config.pm)
	// declares a resolve_type that reads "type" from the existing
	// storage configuration, and none of the update variants lists it.
	"PUT /storage/{storage}": true,
	// The spec's own type-property-schema says resource-type is
	// "Automatically determined from the service ID."
	"POST /cluster/ha/resources/{sid}/migrate": true,
}

// journalLinesSchema is the response shape of the journal endpoints on
// every Proxmox product: a JSON array of pre-rendered log lines. Since
// proxmox-mini-journalreader 1.7 the reader binary writes the whole
// {"data":[...],"success":1} API envelope itself and the servers stream
// its stdout straight through as the response body, so the data array is
// still a list of strings; with structured=1 the entries are objects
// instead, which callers decode from the raw response.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var journalLinesSchema = &schema{
	Type:  schemaTypeArray,
	Items: &schema{Type: schemaTypeString},
	Description: "One pre-rendered log line per entry. With Structured set the server returns one object per entry " +
		"instead, which this type cannot decode; fetch the same path through GetRawCtx and decode the data array yourself.",
}

// noDataSchema marks the realm updates of PBS and PDM, whose handlers declare
// the realm configuration as their response but return nothing. With the
// declared schema, a saved update would come back as an empty-data error.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var noDataSchema = &schema{Type: schemaTypeNull}

// tlsProbeSchema is the response of the PDM calls that probe a TLS
// certificate. The handlers return pdm-api-types' TlsProbeOutcome, which
// serializes as either a string or an object, so it stays raw JSON.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var tlsProbeSchema = &schema{
	Description: "The JSON string \"TrustedCertificate\" when the certificate is trusted, or an object whose only key, " +
		"\"UntrustedCertificate\", holds the certificate information, including its fingerprint.",
}

// pveReturnsOverrides supplies the correct "returns" schema for PVE
// endpoints whose vendored _data/apidoc.json entry is incomplete. The
// journal entry matches the spec's array-of-string shape and only adds
// the structured-mode caveat to the response doc.
//
//nolint:gochecknoglobals // hand-authored override table, read-only after init
var pveReturnsOverrides = map[string]*schema{
	keyNodesJournal: journalLinesSchema,
}

// upidSchema is the response of the PBS calls that start a worker task.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var upidSchema = &schema{Type: schemaTypeString, Description: "Unique Process/Task Identifier"}

// rrdPointsSchema is the response of the PBS RRD calls. Each point carries
// "time" plus the metrics that have a value at that time.
//
//nolint:gochecknoglobals // hand-authored override schema, read-only after init
var rrdPointsSchema = &schema{
	Type:        schemaTypeArray,
	Items:       &schema{Type: schemaTypeObject},
	Description: "One object per point in time, with \"time\" and each metric that has a value there.",
}

// pbsReturnsOverrides supplies the correct "returns" schema for PBS
// endpoints whose vendored _data/pbs-apidoc.json entry is wrong. Consulted
// in collectEndpoints exactly like pdmReturnsOverrides.
//
//nolint:gochecknoglobals // hand-authored override table, mirrors the dialects map above
var pbsReturnsOverrides = map[string]*schema{
	"PUT /config/access/ad/{realm}":     noDataSchema,
	"PUT /config/access/ldap/{realm}":   noDataSchema,
	"PUT /config/access/openid/{realm}": noDataSchema,
	"PUT /config/access/pam":            noDataSchema,
	"PUT /config/access/pbs":            noDataSchema,

	// PBS 4.2 turned the journal handler into an AsyncHttp streaming
	// response (method DOWNLOAD in the apidoc) and the schema macro now
	// emits "returns": {"type": "null"} for it. The body is unchanged:
	// the standard envelope around an array of lines.
	keyNodesJournal: journalLinesSchema,
	// The task log is streamed by an AsyncHttp handler too.
	"GET /nodes/{node}/tasks/{upid}/log": taskLogLinesSchema,

	// The handlers below return data but declare no return type, so the
	// schema macro emits "returns": {"type": "null"} for them. The shapes
	// come from the handlers' Rust return types in proxmox-backup 4.2.16.
	"POST /admin/prune/{id}/run":                       upidSchema,
	"POST /admin/sync/{id}/run":                        upidSchema,
	"POST /admin/verify/{id}/run":                      upidSchema,
	"POST /config/acme/account":                        upidSchema,
	"PUT /config/acme/account/{name}":                  upidSchema,
	"DELETE /config/acme/account/{name}":               upidSchema,
	"POST /config/datastore":                           upidSchema,
	"POST /nodes/{node}/certificates/acme/certificate": upidSchema,
	"PUT /nodes/{node}/certificates/acme/certificate":  upidSchema,
	"PUT /nodes/{node}/network":                        upidSchema,
	"POST /nodes/{node}/services/{service}/reload":     upidSchema,
	"POST /nodes/{node}/services/{service}/restart":    upidSchema,
	"POST /nodes/{node}/services/{service}/start":      upidSchema,
	"POST /nodes/{node}/services/{service}/stop":       upidSchema,
	"POST /pull":             upidSchema,
	"POST /push":             upidSchema,
	"POST /tape/backup/{id}": upidSchema,

	"GET /admin/datastore/{store}/group-notes": {
		Type: schemaTypeString, Description: "The notes of the backup group.",
	},
	"GET /admin/datastore/{store}/notes": {
		Type: schemaTypeString, Description: "The notes of the snapshot.",
	},
	"GET /admin/datastore/{store}/protected": {
		Type: schemaTypeBoolean, Description: "Whether the snapshot is protected.",
	},
	"GET /tape/media/list/{uuid}/status": {
		Type: schemaTypeString, Description: "One of writable, full, unknown, damaged, or retired.",
	},

	"GET /admin/datastore/{store}/rrd": rrdPointsSchema,
	"GET /nodes/{node}/rrd":            rrdPointsSchema,
	"GET /admin/datastore/{store}/catalog": {
		Type:  schemaTypeArray,
		Items: &schema{Type: schemaTypeObject},
		Description: "One object per entry, with \"filepath\" (Base64), \"text\", \"type\", \"leaf\", " +
			"and for files \"size\" and \"mtime\".",
	},
	"GET /config/s3/{id}/list-buckets": {
		Type:        schemaTypeArray,
		Items:       &schema{Type: schemaTypeObject},
		Description: "One object per bucket, with its \"name\".",
	},
	"GET /nodes": {
		Type:        schemaTypeArray,
		Items:       &schema{Type: schemaTypeObject},
		Description: "A single object with the \"node\" name.",
	},

	"GET /access/tfa/{userid}/{id}": {
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"created": {Type: schemaTypeInteger, Description: "Creation time of this entry as unix epoch."},
			"description": {
				Type: schemaTypeString, Optional: schemaOptional,
				Description: "User chosen description. The server leaves it out when it is empty.",
			},
			"enable": {
				Type: schemaTypeBoolean, Optional: schemaOptional,
				Description: "The server sends this only for a disabled entry, so nil means enabled.",
			},
			"id":   {Type: schemaTypeString, Description: "The id used to reference this entry."},
			"type": {Type: schemaTypeString, Description: "One of totp, u2f, webauthn, recovery, or yubico."},
		},
	},
	"GET /admin/datastore/{store}/active-operations": {
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"read":  {Type: schemaTypeInteger, Description: "Number of active read operations."},
			"write": {Type: schemaTypeInteger, Description: "Number of active write operations."},
		},
	},
	"DELETE /admin/datastore/{store}/namespace": {
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"protected-snapshots": {Type: schemaTypeInteger, Description: "Protected snapshots that were kept."},
			"removed-groups":      {Type: schemaTypeInteger, Description: "Backup groups that were removed."},
			"removed-snapshots":   {Type: schemaTypeInteger, Description: "Snapshots that were removed."},
		},
	},
	"POST /config/encryption-keys": {
		Type:        schemaTypeObject,
		Description: "The stored key. Data holds the secret key material, so keep it out of logs.",
		Properties: map[string]*schema{
			"created":     {Type: schemaTypeString, Description: "Creation time in RFC 3339 format."},
			"data":        {Type: schemaTypeString, Description: "The key itself, encoded as Base64."},
			"fingerprint": {Type: schemaTypeString, Optional: schemaOptional, Description: "The key fingerprint."},
			"hint":        {Type: schemaTypeString, Optional: schemaOptional, Description: "Password hint."},
			"kdf": {
				Type: schemaTypeObject, Optional: schemaOptional,
				Description: "Key derivation settings, or null for a key without a password.",
			},
			"modified": {Type: schemaTypeString, Description: "Modification time in RFC 3339 format."},
		},
	},
	// The handler answers null when systemd has no description of the unit.
	"GET /nodes/{node}/services/{service}/state": {
		Type:     schemaTypeObject,
		Optional: schemaOptional,
		Properties: map[string]*schema{
			"desc":       {Type: schemaTypeString, Description: "Description of the service."},
			"name":       {Type: schemaTypeString, Description: "Name of the systemd unit."},
			"service":    {Type: schemaTypeString, Description: "Service ID."},
			"state":      {Type: schemaTypeString, Description: "The systemd sub state, such as running or dead."},
			"unit-state": {Type: schemaTypeString, Description: "The systemd unit file state, such as enabled."},
		},
	},
	"GET /status/metrics": {
		Type: schemaTypeObject,
		Properties: map[string]*schema{
			"data": {
				Type: schemaTypeArray, Items: &schema{Type: schemaTypeObject},
				Description: "One object per data point, with \"id\", \"metric\", \"timestamp\", \"type\", and \"value\".",
			},
		},
	},
}

// pdmReturnsOverrides supplies the correct "returns" schema for PDM
// endpoints whose vendored _data/pdm-apidoc.json entry is wrong: either
// "returns": {"type": "null"} on an endpoint that genuinely returns data
// (the proxy/listing endpoints below), or a schema that does not describe
// the response body (the task-log, token, and realm entries). Every entry
// is consulted in collectEndpoints, which is the single point everything
// downstream reads endpt.Info.Returns from, so one override fixes response
// type generation, struct field emission, and the isResponseEmptyOk guard
// together. Array-of-object and bare-scalar shapes are left permissive
// (json.RawMessage / []json.RawMessage) since goTypeFor collapses those
// regardless of how much nested detail is supplied.
//
//nolint:gochecknoglobals // hand-authored override table, mirrors the dialects map above
var pdmReturnsOverrides = map[string]*schema{
	"GET /nodes": {
		Type:  schemaTypeArray,
		Items: &schema{Type: schemaTypeObject},
	},
	keyNodesJournal: journalLinesSchema,

	"PUT /config/access/pam": noDataSchema,
	"PUT /config/access/pdm": noDataSchema,

	"POST /pbs/probe-tls":                         tlsProbeSchema,
	"POST /pve/probe-tls":                         tlsProbeSchema,
	"POST /remotes/remote/{id}/probe-certificate": tlsProbeSchema,

	// The spec is right about the type. The override explains where the
	// digest that PUT requires comes from, since the server sends it
	// beside "data" and the typed response cannot carry it.
	"GET /config/folders/notes": {
		Type: schemaTypeString,
		Description: "Folder notes in Markdown format. UpdateFoldersNotes requires the digest of the current notes, " +
			"which is the lowercase hex SHA-256 of the decoded text.",
	},

	// PDM-native; no PVE/PBS sibling apidoc entry exists to copy from.
	"GET /auto-install/prepared/{id}": {
		Type: schemaTypeObject,
	},
	"GET /pve/remotes/{remote}/options": {
		Type: schemaTypeObject,
	},
	"GET /pve/remotes/{remote}/qemu/{vmid}/pending": pendingItemsSchema,
	"GET /pve/remotes/{remote}/lxc/{vmid}/pending":  pendingItemsSchema,

	// The PDM-native task log endpoint's own apidoc entry documents one
	// array element's shape without the wrapping array; supply the
	// correct array-of-lines schema.
	"GET /nodes/{node}/tasks/{upid}/log": taskLogLinesSchema,

	// UpdateUsersToken only returns "value" (the freshly generated
	// secret) when the caller set regenerate=true; mark it optional so
	// it generates as *string. The top-level Optional is preserved from
	// the real apidoc entry so isResponseEmptyOk still tolerates the
	// no-body case (see requirement 2).
	"PUT /access/users/{userid}/token/{token-name}": {
		Type:     schemaTypeObject,
		Optional: schemaOptional,
		Properties: map[string]*schema{
			"tokenid":  {Type: schemaTypeString},
			fieldValue: {Type: schemaTypeString, Optional: schemaOptional},
		},
	},
}

// activeDialect is selected once in main from the --dialect flag and read
// everywhere else; the generator is single-threaded.
//
//nolint:gochecknoglobals // set once at startup, read-only afterwards
var activeDialect = dialects["pve"]

// node mirrors the structure of a single tree entry in apidoc.json.
type node struct {
	Path string `json:"path"`
	Text string `json:"text"`
	// Leaf is 0/1 in current specs but is never consumed by codegen;
	// kept raw so a dialect that encodes it as a boolean cannot break
	// spec loading.
	Leaf     json.RawMessage         `json:"leaf,omitempty"`
	Info     map[string]endpointInfo `json:"info"`
	Children []*node                 `json:"children,omitempty"`
}

// endpointInfo describes a single HTTP verb on an endpoint.
type endpointInfo struct {
	Method      string  `json:"method"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Parameters  *schema `json:"parameters,omitempty"`
	Returns     *schema `json:"returns,omitempty"`
	// AllowToken is 0/1 in the PVE spec, absent in PBS, and never
	// consumed by codegen; kept raw for the same reason as node.Leaf.
	AllowToken  json.RawMessage `json:"allowtoken,omitempty"`
	Permissions json.RawMessage `json:"permissions,omitempty"`
}

// schema is a (subset of) JSON-schema definition. We only model the
// bits the PVE spec actually uses.
type schema struct {
	Type        string             `json:"type,omitempty"`
	Description string             `json:"description,omitempty"`
	Properties  map[string]*schema `json:"properties,omitempty"`
	Items       *schema            `json:"items,omitempty"`
	// Optional is encoded as either int 0/1 or string "0"/"1" depending
	// on the endpoint; kept raw and decoded via isOptional().
	Optional json.RawMessage `json:"optional,omitempty"`
	Default  any             `json:"default,omitempty"`
	Enum     []any           `json:"enum,omitempty"`
	Format   json.RawMessage `json:"format,omitempty"`
	Pattern  string          `json:"pattern,omitempty"`
	// Minimum/Maximum are kept as RawMessage because the upstream spec
	// uses both numbers and quoted strings for these fields. The
	// generator does not emit range validation so a typed parse would
	// add fragility for no gain.
	Minimum              json.RawMessage `json:"minimum,omitempty"`
	Maximum              json.RawMessage `json:"maximum,omitempty"`
	AdditionalProperties json.RawMessage `json:"additionalProperties,omitempty"`
	// AllOf and OneOf carry composite parameter schemas. PVE 9.2's HA
	// rule endpoints (pve-ha-manager 5.2) are the first to declare their
	// parameters this way: an allOf of the common properties plus a
	// oneOf with one variant per rule type, discriminated by
	// TypeProperty. PVE 9.3 adds POST /storage and PUT /storage/{storage}
	// (one variant per storage type) and POST
	// /cluster/ha/resources/{sid}/migrate (one per resource type).
	// flattenComposite merges them back into a single Properties map
	// before any emission code looks at them.
	AllOf []*schema `json:"allOf,omitempty"`
	OneOf []*schema `json:"oneOf,omitempty"`
	// TypeProperty names the discriminator parameter selecting a OneOf
	// variant ("type" for HA rules and storage, "resource-type" for HA
	// migrate); TypePropertySchema is its schema.
	TypeProperty       string  `json:"type-property,omitempty"`
	InstanceType       string  `json:"instance-type,omitempty"`
	TypePropertySchema *schema `json:"type-property-schema,omitempty"`
}

// endpoint is a fully resolved (path, verb) tuple ready to emit.
type endpoint struct {
	Path        string
	Verb        string
	Info        endpointInfo
	GoMethod    string
	GoNamespace string
	PathParams  []string // ordered, brace-stripped path-parameter names
}

func main() {
	specPath := flag.String("spec", "_data/apidoc.json", "Path to apidoc.json")
	outDir := flag.String("out", "pkg/api", "Root output directory")
	dialectName := flag.String("dialect", "pve", "Apidoc dialect: pve, pbs, or pdm")

	var nsList stringSlice
	flag.Var(&nsList, "namespace", "Namespace to emit (repeatable). Defaults to every namespace in the spec.")
	flag.Parse()

	cfg, ok := dialects[*dialectName]
	if !ok {
		fmt.Fprintf(os.Stderr, "pvegen: unknown dialect %q (want pve, pbs, or pdm)\n", *dialectName)
		os.Exit(1)
	}

	activeDialect = cfg

	tree, err := loadSpec(*specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pvegen: load spec: %v\n", err)
		os.Exit(1)
	}

	endpoints, err := collectEndpoints(tree)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pvegen: collect endpoints: %v\n", err)
		os.Exit(1)
	}

	byNS := groupByNamespace(endpoints)
	wantNS := buildWantNS(nsList, byNS)

	if len(wantNS) == 0 {
		fmt.Fprintln(os.Stderr, "pvegen: no namespaces selected; nothing to do")
		os.Exit(0)
	}

	emitNamespaces(*outDir, wantNS, byNS)
}

// buildWantNS resolves the set of namespaces to emit from the flag list and
// the namespaces present in the spec. When nsList is empty every namespace in
// byNS is selected.
func buildWantNS(nsList stringSlice, byNS map[string][]endpoint) map[string]bool {
	wantNS := map[string]bool{}

	if len(nsList) == 0 {
		for namespace := range byNS {
			wantNS[namespace] = true
		}

		return wantNS
	}

	for _, namespace := range nsList {
		if _, ok := byNS[namespace]; !ok {
			fmt.Fprintf(os.Stderr, "pvegen: warning: namespace %q not found in spec (skipped)\n", namespace)

			continue
		}

		wantNS[namespace] = true
	}

	return wantNS
}

// emitNamespaces iterates over wantNS in deterministic order and calls
// emitNamespace for each one, exiting on first failure.
func emitNamespaces(outDir string, wantNS map[string]bool, byNS map[string][]endpoint) {
	order := make([]string, 0, len(wantNS))
	for namespace := range wantNS {
		order = append(order, namespace)
	}

	sort.Strings(order)

	for _, namespace := range order {
		eps := byNS[namespace]
		if len(eps) == 0 {
			fmt.Fprintf(os.Stderr, "pvegen: warning: namespace %q has no endpoints in spec\n", namespace)

			continue
		}

		err := emitNamespace(outDir, namespace, eps)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pvegen: emit %s: %v\n", namespace, err)
			os.Exit(1)
		}

		fmt.Fprintf(os.Stderr, "pvegen: wrote namespace %q (%d endpoints)\n", namespace, len(eps))
	}
}

// stringSlice implements flag.Value for repeatable string flags.
type stringSlice []string

func (slice *stringSlice) String() string { return strings.Join(*slice, ",") }
func (slice *stringSlice) Set(val string) error {
	*slice = append(*slice, val)

	return nil
}

// loadSpec reads apidoc.json and returns the top-level node list.
func loadSpec(path string) ([]*node, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var tree []*node

	err = json.Unmarshal(raw, &tree)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	if len(tree) == 0 {
		return nil, fmt.Errorf("%w: %s", errEmptySpec, path)
	}

	return tree, nil
}

// collectEndpoints walks the tree and returns one endpoint per
// (path, verb). Output is sorted by (path, verb) for deterministic
// generation. Every entry of the active dialect's override tables must
// match an endpoint in the tree, and every property override must name
// a property the spec declares; otherwise an upstream rename would leave
// the override silently dead, so the mismatch is returned as an error.
func collectEndpoints(tree []*node) ([]endpoint, error) {
	var (
		out     []endpoint
		errs    []error
		walk    func(*node)
		tracker = newOverrideTracker()
	)

	walk = func(treeNode *node) {
		if treeNode == nil {
			return
		}

		verbs := make([]string, 0, len(treeNode.Info))
		for verb := range treeNode.Info {
			verbs = append(verbs, verb)
		}

		sort.Strings(verbs)

		for _, verb := range verbs {
			info, err := tracker.apply(verb+" "+treeNode.Path, treeNode.Info[verb])
			if err != nil {
				errs = append(errs, err)
			}

			out = append(out, endpoint{
				Path:        treeNode.Path,
				Verb:        verb,
				Info:        info,
				GoNamespace: namespaceOf(treeNode.Path),
				PathParams:  extractPathParams(treeNode.Path),
			})
		}

		for _, child := range treeNode.Children {
			walk(child)
		}
	}
	for _, root := range tree {
		walk(root)
	}

	errs = append(errs, tracker.unused()...)

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}

		return out[i].Verb < out[j].Verb
	})

	return out, nil
}

// overrideTracker applies the active dialect's override tables to each
// endpoint and records which entries were consumed, so collectEndpoints
// can report the ones that matched nothing.
type overrideTracker struct {
	usedReturns        map[string]bool
	usedPatches        map[string]bool
	usedDiscriminators map[string]bool
}

func newOverrideTracker() *overrideTracker {
	return &overrideTracker{
		usedReturns:        map[string]bool{},
		usedPatches:        map[string]bool{},
		usedDiscriminators: map[string]bool{},
	}
}

// apply flattens composite schemas and substitutes the overrides keyed by
// "VERB /path" into info. An optional-discriminator entry whose endpoint
// declares no discriminator, or a property override that cannot be
// applied, is returned as an error naming the endpoint; info is returned
// as far as it got so the caller can still list the endpoint.
func (tracker *overrideTracker) apply(key string, info endpointInfo) (endpointInfo, error) {
	var discriminatorErr error

	optionalDiscriminator := activeDialect.optionalDiscriminators[key]
	if optionalDiscriminator {
		tracker.usedDiscriminators[key] = true

		if !hasDiscriminator(info.Parameters) {
			discriminatorErr = fmt.Errorf("%s: %w", key, errNoDiscriminator)
		}
	}

	info.Parameters = flattenComposite(info.Parameters, optionalDiscriminator)
	info.Returns = flattenComposite(info.Returns, false)

	if override, ok := activeDialect.returnsOverrides[key]; ok {
		info.Returns = override
		tracker.usedReturns[key] = true
	}

	patches, ok := activeDialect.returnsPropertyOverrides[key]
	if !ok {
		return info, discriminatorErr
	}

	tracker.usedPatches[key] = true

	patched, err := patchReturnsProperties(info.Returns, patches)
	if err != nil {
		return info, errors.Join(discriminatorErr, fmt.Errorf("%s: %w", key, err))
	}

	info.Returns = patched

	return info, discriminatorErr
}

// unused returns one error per override table entry no endpoint consumed,
// in sorted key order.
func (tracker *overrideTracker) unused() []error {
	var errs []error

	for _, key := range sortedKeys(activeDialect.returnsOverrides) {
		if !tracker.usedReturns[key] {
			errs = append(errs, fmt.Errorf("%w: returnsOverrides[%q]", errUnusedOverride, key))
		}
	}

	for _, key := range sortedKeys(activeDialect.returnsPropertyOverrides) {
		if !tracker.usedPatches[key] {
			errs = append(errs, fmt.Errorf("%w: returnsPropertyOverrides[%q]", errUnusedOverride, key))
		}
	}

	for _, key := range sortedKeys(activeDialect.optionalDiscriminators) {
		if !tracker.usedDiscriminators[key] {
			errs = append(errs, fmt.Errorf("%w: optionalDiscriminators[%q]", errUnusedOverride, key))
		}
	}

	return errs
}

// sortedKeys returns the keys of table in sorted order so error output
// and every other consumer stays deterministic.
func sortedKeys[V any](table map[string]V) []string {
	keys := make([]string, 0, len(table))
	for key := range table {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}

// patchReturnsProperties returns a copy of returns whose named properties
// carry the patch schemas' Type, Items, and Properties, inheriting the
// spec's Description and Optional when the patch leaves them empty. With
// no patches the input is returned untouched. A nil or non-object
// returns schema, or a patch naming a property the spec does not
// declare, is an error: either means the spec moved out from under the
// override, and silently inventing the property would hide that.
func patchReturnsProperties(returns *schema, patches map[string]*schema) (*schema, error) {
	if len(patches) == 0 {
		return returns, nil
	}

	if returns == nil || returns.Type != schemaTypeObject {
		return nil, errPatchTarget
	}

	patched := *returns
	patched.Properties = make(map[string]*schema, len(returns.Properties))

	for name, prop := range returns.Properties {
		patched.Properties[name] = prop
	}

	for _, name := range sortedKeys(patches) {
		orig, ok := returns.Properties[name]
		if !ok {
			return nil, fmt.Errorf("%w: %q", errPatchProperty, name)
		}

		merged := *patches[name]

		if merged.Description == "" {
			merged.Description = orig.Description
		}

		if len(merged.Optional) == 0 {
			merged.Optional = orig.Optional
		}

		patched.Properties[name] = &merged
	}

	return &patched, nil
}

// flattenComposite returns objSchema with any allOf/oneOf composition
// merged into a single flat Properties map, which is the only shape the
// emission code understands. Plain Properties declared next to the
// composition are kept. A schema with no composition is returned
// untouched. Both parameters and returns pass through here, so a
// response that moves to this encoding upstream keeps its fields too.
//
// The merge rules mirror what the PVE API server enforces on the wire:
//
//   - allOf: every member's properties apply, so a property required by
//     any member is required in the flattened struct.
//   - oneOf: the request carries exactly one variant, so the flattened
//     struct is the union of every variant's properties. A property is
//     required only when every variant declares it required; a property
//     missing from, or optional in, any variant becomes optional. The
//     discriminator named by TypeProperty is added from
//     TypePropertySchema, replacing any variant's own declaration of it,
//     and forced required so the caller can always select the variant.
//     With optionalDiscriminator set it is forced optional instead, for
//     endpoints whose server resolves the variant itself (see
//     dialectConfig.optionalDiscriminators).
//
// Where two members declare the same property, the required declaration
// wins for allOf and the first variant's schema (with optionality
// recomputed) wins for oneOf. When variants describe the same property
// differently, the descriptions are concatenated, each labelled with the
// variant's discriminator value, so the emitted field doc covers every
// meaning.
func flattenComposite(objSchema *schema, optionalDiscriminator bool) *schema {
	if objSchema == nil || (len(objSchema.AllOf) == 0 && len(objSchema.OneOf) == 0) {
		return objSchema
	}

	flat := *objSchema
	flat.Properties = compositeProperties(objSchema, optionalDiscriminator)
	flat.AllOf = nil
	flat.OneOf = nil
	flat.TypeProperty = ""
	flat.TypePropertySchema = nil

	if flat.Type == "" {
		flat.Type = schemaTypeObject
	}

	return &flat
}

// compositeProperties recursively resolves the property set of a schema
// that may combine plain Properties with AllOf members and OneOf variants.
// See flattenComposite for the merge rules and optionalDiscriminator.
func compositeProperties(objSchema *schema, optionalDiscriminator bool) map[string]*schema {
	props := map[string]*schema{}
	if objSchema == nil {
		return props
	}

	for name, prop := range objSchema.Properties {
		props[name] = prop
	}

	for _, member := range objSchema.AllOf {
		for name, prop := range compositeProperties(member, optionalDiscriminator) {
			mergeRequiredWins(props, name, prop)
		}
	}

	if len(objSchema.OneOf) > 0 {
		for name, prop := range oneOfUnion(objSchema.OneOf, objSchema.TypeProperty, optionalDiscriminator) {
			mergeRequiredWins(props, name, prop)
		}
	}

	if objSchema.TypeProperty != "" && objSchema.TypePropertySchema != nil {
		discriminator := *objSchema.TypePropertySchema

		discriminator.Optional = nil
		if optionalDiscriminator {
			discriminator.Optional = schemaOptional
		}

		props[objSchema.TypeProperty] = &discriminator
	}

	return props
}

// hasDiscriminator reports whether objSchema, or any allOf member or
// oneOf variant nested in it, names a type-property discriminator. Only
// the composition itself is searched, never the schemas of individual
// properties, because flattenComposite resolves discriminators only there.
func hasDiscriminator(objSchema *schema) bool {
	if objSchema == nil {
		return false
	}

	if objSchema.TypeProperty != "" {
		return true
	}

	for _, member := range slices.Concat(objSchema.AllOf, objSchema.OneOf) {
		if hasDiscriminator(member) {
			return true
		}
	}

	return false
}

// mergeRequiredWins stores prop under name unless an existing entry is
// already required while prop is optional: the stricter declaration is the
// one the server enforces when both apply.
func mergeRequiredWins(props map[string]*schema, name string, prop *schema) {
	existing, exists := props[name]
	if exists && !isOptional(existing) && isOptional(prop) {
		return
	}

	props[name] = prop
}

// oneOfUnion returns the union of every variant's properties with
// optionality recomputed: required only when present and required in all
// variants. The first variant declaring a property supplies its schema;
// when that schema must be relaxed to optional, or its description
// extended with another variant's differing description, a copy is
// stored so the spec tree itself is never mutated. typeProperty names the
// discriminator and, together with each variant's InstanceType, labels
// the merged descriptions. optionalDiscriminator is passed through to any
// discriminator nested inside a variant.
func oneOfUnion(variants []*schema, typeProperty string, optionalDiscriminator bool) map[string]*schema {
	resolved := make([]map[string]*schema, 0, len(variants))
	for _, variant := range variants {
		resolved = append(resolved, compositeProperties(variant, optionalDiscriminator))
	}

	union := map[string]*schema{}

	for _, variantProps := range resolved {
		for name, prop := range variantProps {
			if _, seen := union[name]; seen {
				continue
			}

			requiredEverywhere := true

			for _, other := range resolved {
				otherProp, present := other[name]
				if !present || isOptional(otherProp) {
					requiredEverywhere = false

					break
				}
			}

			if requiredEverywhere || isOptional(prop) {
				union[name] = prop

				continue
			}

			relaxed := *prop
			relaxed.Optional = schemaOptional
			union[name] = &relaxed
		}
	}

	for name, prop := range union {
		if desc := variantDescriptions(variants, resolved, name, typeProperty); desc != prop.Description {
			described := *prop
			described.Description = desc
			union[name] = &described
		}
	}

	return union
}

// variantDescriptions returns the description of property name across
// the oneOf variants: the single shared description when every variant
// agrees, otherwise each distinct description in variant order, prefixed
// with "With <typeProperty>=<instance-type>:" where the variant is
// labelled.
func variantDescriptions(variants []*schema, resolved []map[string]*schema, name, typeProperty string) string {
	var distinct, labelled []string

	for idx, variantProps := range resolved {
		prop, ok := variantProps[name]
		if !ok || strings.TrimSpace(prop.Description) == "" {
			continue
		}

		desc := strings.TrimSpace(prop.Description)
		if slices.Contains(distinct, desc) {
			continue
		}

		distinct = append(distinct, desc)

		if typeProperty != "" && variants[idx].InstanceType != "" {
			desc = "With " + typeProperty + "=" + variants[idx].InstanceType + ": " + desc
		}

		labelled = append(labelled, desc)
	}

	switch len(distinct) {
	case 0:
		return ""
	case 1:
		return distinct[0]
	default:
		return strings.Join(labelled, " ")
	}
}

// namespaceOf returns the top-level path segment for grouping. For
// "/version" the namespace is "version"; for "/nodes/{node}/qemu/..."
// it is "nodes". The root path "/" maps to "root".
func namespaceOf(path string) string {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return namespaceRoot
	}

	if idx := strings.Index(trimmed, "/"); idx >= 0 {
		return trimmed[:idx]
	}

	return trimmed
}

// groupByNamespace buckets endpoints by their top-level namespace,
// dropping namespaces the active dialect excludes from emission.
func groupByNamespace(eps []endpoint) map[string][]endpoint {
	out := map[string][]endpoint{}

	for _, endpt := range eps {
		if activeDialect.skipNamespaces[endpt.GoNamespace] {
			continue
		}

		out[endpt.GoNamespace] = append(out[endpt.GoNamespace], endpt)
	}

	return out
}

// extractPathParams returns the ordered list of {placeholder} names in
// the path, brace-stripped. "/nodes/{node}/qemu/{vmid}/status" yields
// ["node", "vmid"].
func extractPathParams(path string) []string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")

	var out []string

	for _, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			out = append(out, part[1:len(part)-1])
		}
	}

	return out
}

// goMethodBaseName turns an (HTTP verb, path) into the unqualified
// PascalCase identifier for the generated method. Collisions inside
// the same namespace are resolved by the caller (see assignMethodNames).
//
// Rules:
//
//   - GET    on a path whose last segment is dynamic ("{xxx}") → "Get..."
//   - GET    on a non-dynamic path                           → "List..." when the spec marks a non-leaf, "Get..." otherwise
//   - POST   → "Create..."
//   - PUT    → "Update..."
//   - DELETE → "Delete..."
//
// The resource portion is the full PascalCase path with brace
// placeholders dropped. The full path is used (rather than just the
// trailing segment) because the spec has many endpoints whose trailing
// segment alone ("config", "status", "current") is non-unique within a
// namespace.
func goMethodBaseName(endpt endpoint) string {
	resource := pascalFromPath(endpt.Path)

	var prefix string

	switch strings.ToUpper(endpt.Verb) {
	case verbHTTPGet:
		if endsInPathParam(endpt.Path) {
			prefix = methodPrefixGet
		} else {
			prefix = "List"
		}
	case verbHTTPPost:
		prefix = "Create"
	case verbHTTPPut:
		prefix = "Update"
	case verbHTTPDelete:
		prefix = "Delete"
	default:
		prefix = pascalize(strings.ToLower(endpt.Verb))
	}

	// Drop the leading namespace segment from the resource so the
	// emitted name reads naturally ("ListUsers", not "ListAccessUsers"
	// inside package access). We keep the namespace prefix only when
	// stripping it would yield an empty identifier.
	ns := pascalize(endpt.GoNamespace)
	if ns != "" && strings.HasPrefix(resource, ns) {
		stripped := strings.TrimPrefix(resource, ns)
		if stripped != "" {
			resource = stripped
		}
	}

	if resource == "" {
		resource = identifierRoot
	}

	return prefix + resource
}

// endsInPathParam reports whether the trailing path segment is a brace
// placeholder. Used to distinguish singular-resource GETs (return a
// single item, named GetX) from collection GETs (return a list, named
// ListX).
func endsInPathParam(path string) bool {
	trimmed := strings.TrimSuffix(path, "/")
	if trimmed == "" {
		return false
	}

	idx := strings.LastIndex(trimmed, "/")
	last := trimmed[idx+1:]

	return strings.HasPrefix(last, "{") && strings.HasSuffix(last, "}")
}

// assignMethodNames mutates eps in place, filling endpoint.GoMethod
// with collision-free identifiers. Endpoints are sorted by (path,
// verb) on entry, so the order of disambiguation is stable.
func assignMethodNames(eps []endpoint) {
	seen := map[string]int{}

	for idx := range eps {
		key := strings.ToUpper(eps[idx].Verb) + " " + eps[idx].Path
		if override, ok := activeDialect.methodNameOverrides[key]; ok {
			eps[idx].GoMethod = override
			seen[override]++

			continue
		}

		base := goMethodBaseName(eps[idx])
		name := base

		if count, ok := seen[base]; ok {
			// Append a 2-based numeric suffix to keep the first hit
			// unsuffixed. This is deterministic given the input order.
			name = fmt.Sprintf("%s%d", base, count+1)
			seen[base] = count + 1
		} else {
			seen[base] = 1
		}

		eps[idx].GoMethod = name
	}
}

// pascalFromPath returns a PascalCase identifier built from the
// non-parameter segments of a path. "/version" → "Version".
// "/nodes/{node}/qemu/{vmid}/status/current" → "NodesQemuStatusCurrent".
// Brace placeholders are dropped because they become Go method
// parameters, not part of the method name.
func pascalFromPath(path string) string {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return identifierRoot
	}

	parts := strings.Split(trimmed, "/")

	var kept []string

	for _, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			continue
		}

		kept = append(kept, part)
	}

	var builder strings.Builder
	for _, part := range kept {
		builder.WriteString(pascalize(part))
	}

	if builder.Len() == 0 {
		return identifierRoot
	}

	return builder.String()
}

// pascalize converts a snake_case / dash-case / dotted token to
// PascalCase. Empty input yields "". Non-identifier characters such
// as brackets ("link[n]") are stripped before splitting; the caller
// keeps the original spelling for the JSON tag.
func pascalize(token string) string {
	if token == "" {
		return ""
	}

	token = sanitizeIdentChars(token)

	parts := splitOnAny(token, "-_.")

	var builder strings.Builder

	for _, part := range parts {
		if part == "" {
			continue
		}

		builder.WriteString(strings.ToUpper(part[:1]))
		builder.WriteString(part[1:])
	}

	return builder.String()
}

// camelize converts a snake_case / dash-case / dotted token to
// camelCase (first letter lower).
func camelize(token string) string {
	pc := pascalize(token)
	if pc == "" {
		return ""
	}

	return strings.ToLower(pc[:1]) + pc[1:]
}

// goIdentSafe returns ident if it is a non-reserved Go identifier, else
// returns ident with a trailing underscore so it does not collide with a
// keyword or predeclared name.
func goIdentSafe(ident string) string {
	switch ident {
	case "type", "range", "func", "default", "select", "chan", "map",
		"interface", "struct", "package", "import", "return", "if",
		"else", "for", "switch", "case", "break", "continue", "goto",
		"defer", "go", "const", "var", "fallthrough":
		return ident + "_"
	}

	return ident
}

func splitOnAny(str, seps string) []string {
	return strings.FieldsFunc(str, func(ch rune) bool {
		return strings.ContainsRune(seps, ch)
	})
}

// sanitizeIdentChars drops every rune that is not a letter, digit, or
// underscore. The PVE spec uses bracket suffixes like "link[n]" or
// "ip[%d]" to denote indexed arrays; those are not legal Go
// identifiers and must be stripped before Pascal-casing.
func sanitizeIdentChars(str string) string {
	var builder strings.Builder

	for _, char := range str {
		switch {
		case char >= 'a' && char <= 'z':
			builder.WriteRune(char)
		case char >= 'A' && char <= 'Z':
			builder.WriteRune(char)
		case char >= '0' && char <= '9':
			builder.WriteRune(char)
		case char == '_' || char == '-' || char == '.':
			builder.WriteRune(char)
		}
	}

	return builder.String()
}

// emitNamespace writes both the generated source and the smoke test
// for the given namespace.
func emitNamespace(outRoot, nsName string, eps []endpoint) error {
	// Sort and assign collision-free method names before emission.
	sort.SliceStable(eps, func(i, j int) bool {
		if eps[i].Path != eps[j].Path {
			return eps[i].Path < eps[j].Path
		}

		return eps[i].Verb < eps[j].Verb
	})
	assignMethodNames(eps)

	dirName := nsName
	if override, ok := activeDialect.namespaceOutputDir[nsName]; ok {
		dirName = override
	}

	pkgName := dirName
	dir := filepath.Join(outRoot, dirName)

	err := os.MkdirAll(dir, dirPerm)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	err = emitNamespaceSource(dir, dirName, pkgName, nsName, eps)
	if err != nil {
		return err
	}

	// Smoke tests are skipped for namespaces the dialect marks as owned
	// by hand-written tests (PVE's version package) so the generator
	// never stomps on them.
	if !activeDialect.skipSmokeTests[nsName] {
		err = emitNamespaceSmokeTest(dir, dirName, pkgName, nsName, eps)
		if err != nil {
			return err
		}
	}

	return nil
}

// emitNamespaceSource renders, formats, and writes the _gen.go file for a namespace.
func emitNamespaceSource(dir, dirName, pkgName, nsName string, eps []endpoint) error {
	src, err := renderNamespaceSource(pkgName, nsName, eps)
	if err != nil {
		return fmt.Errorf("render source: %w", err)
	}

	formatted, err := format.Source(src)
	if err != nil {
		return fmt.Errorf("gofmt generated source: %w\n--- source ---\n%s", err, src)
	}

	target := filepath.Join(dir, dirName+"_gen.go")

	err = writeIfChanged(target, formatted)
	if err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}

	return nil
}

// emitNamespaceSmokeTest renders, formats, and writes the _smoke_test.go file for a namespace.
func emitNamespaceSmokeTest(dir, dirName, pkgName, nsName string, eps []endpoint) error {
	smokeSrc := renderNamespaceSmokeTest(pkgName, nsName, eps)

	smokeFormatted, err := format.Source(smokeSrc)
	if err != nil {
		return fmt.Errorf("gofmt smoke test: %w\n--- source ---\n%s", err, smokeSrc)
	}

	smokeTarget := filepath.Join(dir, dirName+"_smoke_test.go")

	err = writeIfChanged(smokeTarget, smokeFormatted)
	if err != nil {
		return fmt.Errorf("write %s: %w", smokeTarget, err)
	}

	return nil
}

// renderNamespaceSourceHeader writes the package declaration and import block
// into builder.
func renderNamespaceSourceHeader(builder *strings.Builder, pkgName, ns string) {
	fmt.Fprintf(builder, "// Code generated by cmd/pvegen. DO NOT EDIT.\n\n")
	fmt.Fprintf(builder, "// Package %s exposes typed bindings for the PVE /%s endpoint family.\n", pkgName, ns)
	fmt.Fprintf(builder, "package %s\n\n", pkgName)
	builder.WriteString("import (\n")
	builder.WriteString("\t\"context\"\n")
	builder.WriteString("\t\"encoding/json\"\n")
	builder.WriteString("\t\"fmt\"\n")
	builder.WriteString("\t\"net/url\"\n")
	builder.WriteString("\t\"sort\"\n")
	builder.WriteString("\t\"strconv\"\n")
	builder.WriteString("\t\"strings\"\n\n")
	builder.WriteString("\t\"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client\"\n")
	builder.WriteString(")\n\n")

	// Suppress "imported and not used" when a namespace happens to use
	// no Params (and therefore no strings). All current namespaces use
	// at least one Params struct, but keep a defensive blank reference
	// so the file always compiles even if a future spec shrinks.
	builder.WriteString("var _ = strings.TrimPrefix\n")
	builder.WriteString("var _ = json.RawMessage(nil)\n")
	builder.WriteString("var _ = url.PathEscape\n")
	builder.WriteString("var _ = sort.Ints\n")
	builder.WriteString("var _ = strconv.Itoa\n\n")
}

// renderNamespaceServiceInterface writes the Service interface declaration
// into builder.
func renderNamespaceServiceInterface(builder *strings.Builder, ns string, eps []endpoint) {
	builder.WriteString("// Service exposes typed operations on the /" + ns + " endpoint family.\n")
	builder.WriteString("type Service interface {\n")

	for _, endpt := range eps {
		sig := renderMethodSignature(endpt, true)
		fmt.Fprintf(builder, "\t// %s %s %s\n", endpt.GoMethod, endpt.Verb, endpt.Path)

		desc := escapeDoc(endpt.Info.Description)
		if desc != "" {
			fmt.Fprintf(builder, "\t// %s\n", desc)
		}

		fmt.Fprintf(builder, "\t%s\n", sig)
	}

	builder.WriteString("}\n\n")
}

// renderNamespaceSource builds the full _gen.go source for a namespace.
func renderNamespaceSource(pkgName, ns string, eps []endpoint) ([]byte, error) {
	var builder strings.Builder

	renderNamespaceSourceHeader(&builder, pkgName, ns)
	renderNamespaceServiceInterface(&builder, ns, eps)

	// Constructor + concrete service.
	fmt.Fprintf(&builder, `// New constructs a Service backed by the given pkg/client.Client.
// The client owns authentication, TLS, retries, and logging; this
// service only translates between typed Go shapes and the raw client.
func New(c client.Client) Service {
	if c == nil {
		panic("%s: New called with nil client")
	}
	return &service{c: c}
}

type service struct {
	c client.Client
}
`, pkgName)

	builder.WriteString("\n")

	// Per-endpoint: Params struct, Response struct, method impl.
	for _, endpt := range eps {
		err := renderEndpoint(&builder, pkgName, endpt)
		if err != nil {
			return nil, fmt.Errorf("endpoint %s %s: %w", endpt.Verb, endpt.Path, err)
		}
	}

	return []byte(builder.String()), nil
}

// renderMethodSignature returns the Go method signature line.
// When forInterface is true the receiver portion is omitted (interface
// method form); when false it includes "(s *service)".
func renderMethodSignature(endpt endpoint, forInterface bool) string {
	var args []string

	args = append(args, "ctx context.Context")
	for _, pathParam := range endpt.PathParams {
		args = append(args, goIdentSafe(camelize(pathParam))+" string")
	}

	hasParams := hasNonPathParams(endpt)
	if hasParams {
		args = append(args, fmt.Sprintf("params *%sParams", endpt.GoMethod))
	}

	respType := responseGoType(endpt)

	var retSig string

	if respType == "" {
		retSig = "error"
	} else {
		retSig = fmt.Sprintf("(*%s, error)", responseTypeName(endpt))
	}

	if forInterface {
		return fmt.Sprintf("%s(%s) %s", endpt.GoMethod, strings.Join(args, ", "), retSig)
	}

	return fmt.Sprintf("(s *service) %s(%s) %s", endpt.GoMethod, strings.Join(args, ", "), retSig)
}

// hasNonPathParams reports whether the endpoint accepts at least one
// non-path query/body parameter. Used to decide whether to emit a
// <Method>Params struct.
func hasNonPathParams(endpt endpoint) bool {
	if endpt.Info.Parameters == nil || len(endpt.Info.Parameters.Properties) == 0 {
		return false
	}

	pathSet := map[string]bool{}
	for _, pathParam := range endpt.PathParams {
		pathSet[pathParam] = true
	}

	for name := range endpt.Info.Parameters.Properties {
		if !pathSet[name] {
			return true
		}
	}

	return false
}

// responseGoType returns the Go type of the response body, or "" when
// the spec declares no return value (e.g. type:null). For object
// returns the typed struct name is returned; the actual struct is
// emitted by renderEndpoint.
func responseGoType(endpt endpoint) string {
	ret := endpt.Info.Returns
	if ret == nil {
		return ""
	}

	if ret.Type == schemaTypeNull {
		return ""
	}

	// For arrays, objects, scalars: there is always something to
	// decode; even a bare scalar returns a typed wrapper.
	return responseTypeName(endpt)
}

// responseTypeName returns the name of the Go type used for the
// endpoint's response. Currently every endpoint with a non-null
// return gets a "<Method>Response" alias for documentation purposes,
// even when the underlying shape is json.RawMessage.
func responseTypeName(endpt endpoint) string {
	return endpt.GoMethod + "Response"
}

// renderEndpoint emits the Params struct, Response type, and method
// implementation for a single endpoint.
func renderEndpoint(builder *strings.Builder, pkgName string, endpt endpoint) error {
	// Params struct.
	if hasNonPathParams(endpt) {
		err := renderParamsStruct(builder, endpt)
		if err != nil {
			return fmt.Errorf("render params: %w", err)
		}
	}

	// Response type.
	respGo := responseGoType(endpt)
	if respGo != "" {
		renderResponseType(builder, endpt)
	}

	// Method body.
	return renderMethodBody(builder, pkgName, endpt)
}

// indexedField carries metadata for a single "base[n]" param family
// found within a Params struct.
type indexedField struct {
	// BaseName is the raw spec base, e.g. "net" for "net[n]".
	BaseName string
	// FieldName is the exported Go field name, e.g. "Net".
	FieldName string
	// Desc is the doc comment text (first occurrence in the spec wins).
	Desc string
}

// pendingIndexed holds intermediate data for an indexed param before emission.
type pendingIndexed struct {
	base      string
	fieldName string
	desc      string
}

// buildIndexedPending collects pending indexed fields from the sorted parameter
// names, skipping duplicates and applying clash guards.
func buildIndexedPending(names []string, endpt endpoint, regularFieldNames map[string]bool) []pendingIndexed {
	emittedIndexed := map[string]bool{}

	var pending []pendingIndexed

	for _, name := range names {
		prop := endpt.Info.Parameters.Properties[name]

		base, ok := isIndexedParam(name)
		if !ok {
			continue
		}

		if emittedIndexed[base] {
			continue
		}

		emittedIndexed[base] = true

		fieldName := sanitizeFieldName(pascalize(base))

		// Clash guard: if the base name produces the same Go identifier
		// as a regular field (e.g. "numa" and "numa[n]" both → "Numa"),
		// append "Map" to the indexed field name so both can coexist.
		if regularFieldNames[fieldName] {
			fieldName += "Map"
		}

		desc := strings.TrimSpace(prop.Description)
		pending = append(pending, pendingIndexed{base: base, fieldName: fieldName, desc: desc})
	}

	return pending
}

// emitRegularFields writes the non-indexed struct fields into builder.
func emitRegularFields(builder *strings.Builder, names []string, endpt endpoint) error {
	for _, name := range names {
		if _, ok := isIndexedParam(name); ok {
			continue
		}

		prop := endpt.Info.Parameters.Properties[name]

		goType, err := goTypeFor(prop)
		if err != nil {
			// Fall back to json.RawMessage rather than failing
			// generation; the spec uses several shapes we deliberately
			// do not model.
			goType = goTypeRawMessage
		}

		opt := isOptional(prop)
		// Every non-path parameter is generated as a pointer so callers
		// can leave it unset. Scalars use *T; collection types keep
		// their zero-value semantics (nil map / nil slice) and are NOT
		// pointer-wrapped.
		if opt && !isAlreadyNilable(goType) {
			goType = "*" + goType
		}

		fieldName := sanitizeFieldName(pascalize(name))

		desc := strings.TrimSpace(prop.Description)
		if desc != "" {
			fmt.Fprintf(builder, "\t// %s %s\n", fieldName, escapeDoc(desc))
		}

		jsonTag := name
		if opt {
			jsonTag += ",omitempty"
		}

		fmt.Fprintf(builder, "\t%s %s `json:\"%s\"`\n", fieldName, goType, jsonTag)
	}

	return nil
}

// emitIndexedFields writes the indexed (map[int]string) struct fields and
// returns the collected indexedField metadata for MarshalJSON generation.
func emitIndexedFields(builder *strings.Builder, pending []pendingIndexed) []indexedField {
	indexedFields := make([]indexedField, 0, len(pending))

	for _, pendItem := range pending {
		if pendItem.desc != "" {
			fmt.Fprintf(builder, "\t// %s (indexed) %s\n", pendItem.fieldName, escapeDoc(pendItem.desc))
		} else {
			fmt.Fprintf(builder, "\t// %s indexed Proxmox param family (e.g. %s0, %s1, ...).\n",
				pendItem.fieldName, pendItem.base, pendItem.base)
		}

		// map[int]string is nilable; no pointer needed.
		fmt.Fprintf(builder, "\t%s map[int]string `json:\"-\"`\n", pendItem.fieldName)

		indexedFields = append(indexedFields, indexedField{
			BaseName:  pendItem.base,
			FieldName: pendItem.fieldName,
			Desc:      pendItem.desc,
		})
	}

	return indexedFields
}

// renderParamsStruct emits "type <Method>Params struct { ... }" and,
// when the endpoint has any indexed ("base[n]") parameters, a custom
// MarshalJSON method that expands map[int]string fields into numbered
// keys ("net0", "net1", …) so the existing JSON-round-trip body
// construction produces correct Proxmox wire format.
func renderParamsStruct(builder *strings.Builder, endpt endpoint) error {
	fmt.Fprintf(builder, "// %sParams is the request payload for %s.\n", endpt.GoMethod, endpt.GoMethod)
	fmt.Fprintf(builder, "type %sParams struct {\n", endpt.GoMethod)

	pathSet := map[string]bool{}
	for _, pathParam := range endpt.PathParams {
		pathSet[pathParam] = true
	}

	names := make([]string, 0, len(endpt.Info.Parameters.Properties))
	for name := range endpt.Info.Parameters.Properties {
		if pathSet[name] {
			continue
		}

		names = append(names, name)
	}

	sort.Strings(names)

	// First pass: collect all regular (non-indexed) field names so we can
	// detect clashes when assigning indexed field names.
	regularFieldNames := map[string]bool{}

	for _, name := range names {
		if _, ok := isIndexedParam(name); ok {
			continue
		}

		fn := sanitizeFieldName(pascalize(name))
		regularFieldNames[fn] = true
	}

	pending := buildIndexedPending(names, endpt, regularFieldNames)

	// Emit regular fields.
	err := emitRegularFields(builder, names, endpt)
	if err != nil {
		return err
	}

	// Emit indexed fields (map[int]string, tagged json:"-").
	indexedFields := emitIndexedFields(builder, pending)

	builder.WriteString("}\n\n")

	// If any indexed fields were emitted, generate a MarshalJSON method
	// that merges normally-tagged fields with the expanded indexed fields.
	if len(indexedFields) > 0 {
		renderIndexedMarshalJSON(builder, endpt.GoMethod, indexedFields)
	}

	return nil
}

// renderIndexedMarshalJSON emits a MarshalJSON method on the Params
// struct that:
//  1. Marshals the struct normally (indexed fields carry json:"-" so they
//     are excluded from the default encoder).
//  2. Decodes the result into a map[string]json.RawMessage.
//  3. For each indexed field with a non-nil map, inserts numbered keys
//     (e.g. "net0", "net1") sorted by index for deterministic wire output.
//  4. Re-encodes and returns the merged map.
func renderIndexedMarshalJSON(builder *strings.Builder, methodName string, fields []indexedField) {
	typeName := methodName + "Params"

	fmt.Fprintf(builder, "// MarshalJSON implements json.Marshaler for %s.\n", typeName)
	fmt.Fprintf(builder, "// It expands indexed map[int]string fields into numbered Proxmox\n")
	fmt.Fprintf(builder, "// param keys (e.g. Net[0] → \"net0\", Net[1] → \"net1\").\n")
	fmt.Fprintf(builder, "func (p %s) MarshalJSON() ([]byte, error) {\n", typeName)

	// Use an alias type to call the default encoder without recursion.
	fmt.Fprintf(builder, "\ttype alias %s\n", typeName)
	fmt.Fprintf(builder, "\tbase, err := json.Marshal(alias(p))\n")
	builder.WriteString("\tif err != nil {\n")
	fmt.Fprintf(builder, "\t\treturn nil, fmt.Errorf(\"%s.MarshalJSON: %%w\", err)\n", typeName)
	builder.WriteString("\t}\n\n")

	builder.WriteString("\tvar merged map[string]json.RawMessage\n")
	builder.WriteString("\tif err = json.Unmarshal(base, &merged); err != nil {\n")
	fmt.Fprintf(builder, "\t\treturn nil, fmt.Errorf(\"%s.MarshalJSON decode base: %%w\", err)\n", typeName)
	builder.WriteString("\t}\n")
	builder.WriteString("\tif merged == nil {\n")
	builder.WriteString("\t\tmerged = make(map[string]json.RawMessage)\n")
	builder.WriteString("\t}\n\n")

	for _, field := range fields {
		fmt.Fprintf(builder, "\t// Expand %s (map[int]string → %s0, %s1, …).\n", field.FieldName, field.BaseName, field.BaseName)
		fmt.Fprintf(builder, "\tif len(p.%s) > 0 {\n", field.FieldName)
		fmt.Fprintf(builder, "\t\tkeys%s := make([]int, 0, len(p.%s))\n", field.FieldName, field.FieldName)
		fmt.Fprintf(builder, "\t\tfor idx := range p.%s {\n", field.FieldName)
		fmt.Fprintf(builder, "\t\t\tkeys%s = append(keys%s, idx)\n", field.FieldName, field.FieldName)
		builder.WriteString("\t\t}\n")
		fmt.Fprintf(builder, "\t\tsort.Ints(keys%s)\n", field.FieldName)
		fmt.Fprintf(builder, "\t\tfor _, idx := range keys%s {\n", field.FieldName)
		fmt.Fprintf(builder, "\t\t\tkey := %s + strconv.Itoa(idx)\n", strconvQuote(field.BaseName))
		fmt.Fprintf(builder, "\t\t\tval, merr := json.Marshal(p.%s[idx])\n", field.FieldName)
		builder.WriteString("\t\t\tif merr != nil {\n")
		fmt.Fprintf(builder, "\t\t\t\treturn nil, fmt.Errorf(\"%s.MarshalJSON %s[%%d]: %%w\", idx, merr)\n",
			typeName, field.BaseName)
		builder.WriteString("\t\t\t}\n")
		builder.WriteString("\t\t\tmerged[key] = val\n")
		builder.WriteString("\t\t}\n")
		builder.WriteString("\t}\n\n")
	}

	builder.WriteString("\treturn json.Marshal(merged)\n")
	builder.WriteString("}\n\n")
}

// isIndexedParam reports whether name follows the PVE "base[n]" or
// "base[%d]" convention and returns (baseName, true) when it does.
// E.g. "net[n]" → ("net", true), "hostname" → ("", false).
func isIndexedParam(name string) (string, bool) {
	match := indexedParamRe.FindStringSubmatch(name)
	if match == nil {
		return "", false
	}

	return match[1], true
}

// sanitizeFieldName guarantees the result is a valid exported Go
// identifier. Some spec parameter names start with a digit or contain
// only digits; prefix those with "Field".
func sanitizeFieldName(fieldName string) string {
	if fieldName == "" {
		return "Field"
	}

	if firstChar := fieldName[0]; firstChar >= '0' && firstChar <= '9' {
		return "Field" + fieldName
	}

	return fieldName
}

// isAlreadyNilable reports whether the given Go type is naturally
// nil-able (slice, map, pointer, interface, json.RawMessage). Those
// do not need an extra * for optional encoding.
func isAlreadyNilable(goType string) bool {
	switch {
	case strings.HasPrefix(goType, "[]"):
		return true
	case strings.HasPrefix(goType, "map["):
		return true
	case strings.HasPrefix(goType, "*"):
		return true
	case goType == goTypeRawMessage:
		return true
	case goType == "interface{}":
		return true
	}

	return false
}

// renderResponseType emits "type <Method>Response ..." sized to the
// shape of the returns schema. Objects become typed structs; arrays
// of objects become []<inner-struct>; everything else falls back to a
// type alias over json.RawMessage so callers can decode further.
func renderResponseType(builder *strings.Builder, endpt endpoint) {
	name := responseTypeName(endpt)
	ret := endpt.Info.Returns

	switch {
	case ret == nil:
		return
	case ret.Type == schemaTypeObject && len(ret.Properties) > 0:
		body, err := renderObjectFields(ret)
		if err != nil {
			// Fallback to json.RawMessage alias on shapes we cannot
			// model. Do NOT call builder.Reset() here — that would wipe every
			// preceding endpoint in the same namespace.
			fmt.Fprintf(builder, "// %s is the raw JSON returned by %s %s. The spec\n", name, endpt.Verb, endpt.Path)
			fmt.Fprintf(builder, "// shape was not modellable as a Go struct; decode further as needed.\n")
			fmt.Fprintf(builder, "type %s = json.RawMessage\n\n", name)

			return
		}

		fmt.Fprintf(builder, "// %s mirrors the shape returned by %s %s.\n", name, endpt.Verb, endpt.Path)
		writeResponseDescription(builder, ret)
		fmt.Fprintf(builder, "type %s struct {\n", name)
		builder.WriteString(body)
		builder.WriteString("}\n\n")
	case ret.Type == schemaTypeArray:
		inner := goTypeRawMessage

		if ret.Items != nil {
			it, err := goTypeFor(ret.Items)
			if err == nil {
				inner = responseIntType(responseFloatType(responseBoolType(it)))
			}
		}

		fmt.Fprintf(builder, "// %s mirrors the shape returned by %s %s.\n", name, endpt.Verb, endpt.Path)
		writeResponseDescription(builder, ret)
		fmt.Fprintf(builder, "type %s []%s\n\n", name, inner)
	default:
		fmt.Fprintf(builder, "// %s is the raw JSON returned by %s %s.\n", name, endpt.Verb, endpt.Path)
		writeResponseDescription(builder, ret)
		fmt.Fprintf(builder, "type %s = json.RawMessage\n\n", name)
	}
}

// writeResponseDescription adds the returns schema's own description, when
// the spec or an override supplies one, as a second doc line on the
// response type so shape caveats reach the caller's editor.
func writeResponseDescription(builder *strings.Builder, ret *schema) {
	if desc := escapeDoc(ret.Description); desc != "" {
		fmt.Fprintf(builder, "// %s\n", desc)
	}
}

// renderObjectFields returns the inner-body text of a typed struct
// (one field per top-level property of the object schema). Lines are
// already indented with a leading tab; the caller wraps "type X
// struct { ... }".
func renderObjectFields(objSchema *schema) (string, error) {
	if objSchema == nil || objSchema.Type != schemaTypeObject || len(objSchema.Properties) == 0 {
		return "", errMissingObjProps
	}

	names := make([]string, 0, len(objSchema.Properties))
	for name := range objSchema.Properties {
		names = append(names, name)
	}

	sort.Strings(names)

	// Numbered-slot families (dev0/dev1/..., net0/net31/..., ...) are
	// implicitly optional regardless of the apidoc's own "optional" flag —
	// see isSlotFamilyMember.
	slotFamilies := slotFamilyStems(names)

	var builder strings.Builder

	for _, name := range names {
		prop := objSchema.Properties[name]

		goType, err := goTypeFor(prop)
		if err != nil {
			// For response shapes, unknown types fall back to RawMessage.
			goType = goTypeRawMessage
		}

		// Response booleans, floats, and integers use the tolerant
		// client.PVEBool, client.PVEFloat, and client.PVEInt: the PVE API
		// renders booleans (true/false, 1/0, "1"/"0", ...) and documented
		// numbers (PSI pressure metrics and firewall rule positions arrive as
		// strings) inconsistently, so plain bool/float64/int64 fail to decode
		// real get-by-id payloads. Request params keep plain types (see
		// emitRegularFields); only response shapes are retyped.
		goType = responseIntType(responseFloatType(responseBoolType(goType)))

		opt := isOptional(prop) || isSlotFamilyMember(name, slotFamilies)
		if opt && !isAlreadyNilable(goType) {
			goType = "*" + goType
		}

		fieldName := sanitizeFieldName(pascalize(name))

		desc := strings.TrimSpace(prop.Description)
		if desc != "" {
			fmt.Fprintf(&builder, "\t// %s %s\n", fieldName, escapeDoc(desc))
		}

		jsonTag := name
		if opt {
			jsonTag += ",omitempty"
		}

		fmt.Fprintf(&builder, "\t%s %s `json:\"%s\"`\n", fieldName, goType, jsonTag)
	}

	return builder.String(), nil
}

// renderMethodBodyHead emits the method signature, nil-ctx guard, and path
// expression into builder, returning the path expression string.
func renderMethodBodyHead(builder *strings.Builder, pkgName string, endpt endpoint, respGo string) {
	sig := renderMethodSignature(endpt, false)

	fmt.Fprintf(builder, "// %s implements Service.%s. %s %s.\n", endpt.GoMethod, endpt.GoMethod, endpt.Verb, endpt.Path)
	fmt.Fprintf(builder, "func %s {\n", sig)
	fmt.Fprintf(builder, "\tif ctx == nil {\n\t\treturn %s fmt.Errorf(\"%s.%s: ctx must not be nil\")\n\t}\n",
		zeroReturnExpr(respGo), pkgName, endpt.GoMethod)

	// Build the path with %s substitution for each path parameter.
	pathExpr := buildPathExpression(endpt)
	builder.WriteString("\tpath := " + pathExpr + "\n")
}

// renderMethodBodyParams emits the body map construction (marshal/unmarshal
// params) into builder.
func renderMethodBodyParams(builder *strings.Builder, pkgName string, endpt endpoint, respGo string) {
	hasParams := hasNonPathParams(endpt)
	if hasParams {
		builder.WriteString("\tvar body map[string]interface{}\n")
		builder.WriteString("\tif params != nil {\n")
		builder.WriteString("\t\traw, err := json.Marshal(params)\n")
		builder.WriteString("\t\tif err != nil {\n")
		fmt.Fprintf(builder, "\t\t\treturn %s fmt.Errorf(\"%s.%s: marshal params: %%w\", err)\n",
			zeroReturnExpr(respGo), pkgName, endpt.GoMethod)
		builder.WriteString("\t\t}\n")
		// Decode with UseNumber so integer params keep their exact digits.
		// Plain Unmarshal turns every JSON number into float64, which the
		// form encoder renders in scientific notation for values >= 1e6
		// (e.g. bwlimit=1048576 -> "1.048576e+06"), which PVE rejects.
		builder.WriteString("\t\tdec := json.NewDecoder(strings.NewReader(string(raw)))\n")
		builder.WriteString("\t\tdec.UseNumber()\n")
		builder.WriteString("\t\terr = dec.Decode(&body)\n")
		builder.WriteString("\t\tif err != nil {\n")
		fmt.Fprintf(builder, "\t\t\treturn %s fmt.Errorf(\"%s.%s: decode params: %%w\", err)\n",
			zeroReturnExpr(respGo), pkgName, endpt.GoMethod)
		builder.WriteString("\t\t}\n")
		renderRawMessageParamOverrides(builder, pkgName, endpt, respGo)
		builder.WriteString("\t}\n")
	} else {
		builder.WriteString("\tvar body map[string]interface{}\n")
	}
}

// renderRawMessageParamOverrides emits, for every json.RawMessage- or
// []json.RawMessage-typed request field, an override that replaces the
// entry the marshal/decode round-trip above just placed in body with the
// field's own compact JSON text. That round-trip decodes a RawMessage
// object into map[string]interface{} and a RawMessage array into
// []interface{}, destroying the type; the form encoder then serializes
// the object as a Proxmox comma-joined option-string (encodeNestedMap)
// or the array as Go's default %v syntax — neither is the JSON the API
// expects for that field. Re-deriving the value from the original typed
// param via json.Marshal (which compacts a Marshaler's output) restores
// it as a single valid JSON-text form value. Scalars, []string, and
// map-valued Raw API params are untouched — this only fires for fields
// whose declared Go type is exactly json.RawMessage or []json.RawMessage.
func renderRawMessageParamOverrides(builder *strings.Builder, pkgName string, endpt endpoint, respGo string) {
	pathSet := map[string]bool{}
	for _, pathParam := range endpt.PathParams {
		pathSet[pathParam] = true
	}

	names := make([]string, 0, len(endpt.Info.Parameters.Properties))

	for name := range endpt.Info.Parameters.Properties {
		if pathSet[name] {
			continue
		}

		if _, ok := isIndexedParam(name); ok {
			continue
		}

		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		prop := endpt.Info.Parameters.Properties[name]

		goType, err := goTypeFor(prop)
		if err != nil {
			goType = goTypeRawMessage
		}

		isSlice := goType == "[]"+goTypeRawMessage
		isScalar := goType == goTypeRawMessage

		if !isSlice && !isScalar {
			continue
		}

		fieldName := sanitizeFieldName(pascalize(name))

		if isSlice {
			fmt.Fprintf(builder, "\t\tif len(params.%s) > 0 {\n", fieldName)
		} else {
			fmt.Fprintf(builder, "\t\tif params.%s != nil {\n", fieldName)
		}

		fmt.Fprintf(builder, "\t\t\tencoded, err := json.Marshal(params.%s)\n", fieldName)
		builder.WriteString("\t\t\tif err != nil {\n")
		fmt.Fprintf(builder, "\t\t\t\treturn %s fmt.Errorf(\"%s.%s: encode %s: %%w\", err)\n",
			zeroReturnExpr(respGo), pkgName, endpt.GoMethod, name)
		builder.WriteString("\t\t\t}\n")
		fmt.Fprintf(builder, "\t\t\tbody[%s] = string(encoded)\n", strconvQuote(name))
		builder.WriteString("\t\t}\n")
	}
}

// renderMethodBodyDispatch emits the client dispatch call and nil-response
// guard into builder. Returns an error for unsupported verbs.
func renderMethodBodyDispatch(builder *strings.Builder, pkgName string, endpt endpoint, respGo string) error {
	var verbCall string

	switch strings.ToUpper(endpt.Verb) {
	case verbHTTPGet:
		verbCall = "GetRawCtx"
	case verbHTTPPost:
		verbCall = "PostRawCtx"
	case verbHTTPPut:
		verbCall = "PutRawCtx"
	case verbHTTPDelete:
		verbCall = "DeleteRawCtx"
	default:
		return fmt.Errorf("unsupported HTTP verb %q on %s: %w", endpt.Verb, endpt.Path, errNilSchema)
	}

	fmt.Fprintf(builder, "\tresp, err := s.c.%s(ctx, path, body)\n", verbCall)
	builder.WriteString("\tif err != nil {\n")
	fmt.Fprintf(builder, "\t\treturn %s fmt.Errorf(\"%s.%s: %%w\", err)\n", zeroReturnExpr(respGo), pkgName, endpt.GoMethod)
	builder.WriteString("\t}\n")
	builder.WriteString("\tif resp == nil {\n")
	fmt.Fprintf(builder, "\t\treturn %s fmt.Errorf(\"%s.%s: nil response from client\")\n",
		zeroReturnExpr(respGo), pkgName, endpt.GoMethod)
	builder.WriteString("\t}\n")

	return nil
}

// renderMethodBodyResponse emits the response-decoding block into builder.
func renderMethodBodyResponse(builder *strings.Builder, pkgName string, endpt endpoint) {
	respName := responseTypeName(endpt)

	builder.WriteString("\tif resp.Data == nil {\n")

	// For alias types and slice types, the zero value is the correct empty result.
	if isResponseEmptyOk(endpt) {
		fmt.Fprintf(builder, "\t\tout := %s{}\n", respName)
		builder.WriteString("\t\treturn &out, nil\n")
	} else {
		fmt.Fprintf(builder, "\t\treturn nil, fmt.Errorf(\"%s.%s: empty data in response (code=%%d)\", resp.Code)\n",
			pkgName, endpt.GoMethod)
	}

	builder.WriteString("\t}\n")
	builder.WriteString("\traw, err := json.Marshal(resp.Data)\n")
	builder.WriteString("\tif err != nil {\n")
	fmt.Fprintf(builder, "\t\treturn nil, fmt.Errorf(\"%s.%s: re-marshal data: %%w\", err)\n", pkgName, endpt.GoMethod)
	builder.WriteString("\t}\n")
	fmt.Fprintf(builder, "\tout := &%s{}\n", respName)
	builder.WriteString("\terr = json.Unmarshal(raw, out)\n")
	builder.WriteString("\tif err != nil {\n")
	fmt.Fprintf(builder, "\t\treturn nil, fmt.Errorf(\"%s.%s: unmarshal data: %%w\", err)\n", pkgName, endpt.GoMethod)
	builder.WriteString("\t}\n")
	builder.WriteString("\treturn out, nil\n")
	builder.WriteString("}\n\n")
}

// renderMethodBody emits the receiver-method implementation.
func renderMethodBody(builder *strings.Builder, pkgName string, endpt endpoint) error {
	respGo := responseGoType(endpt)

	renderMethodBodyHead(builder, pkgName, endpt, respGo)
	renderMethodBodyParams(builder, pkgName, endpt, respGo)

	err := renderMethodBodyDispatch(builder, pkgName, endpt, respGo)
	if err != nil {
		return err
	}

	if respGo == "" {
		builder.WriteString("\t_ = resp\n")
		builder.WriteString("\treturn nil\n")
		builder.WriteString("}\n\n")

		return nil
	}

	// Decode resp.Data into typed response via JSON round-trip.
	renderMethodBodyResponse(builder, pkgName, endpt)

	return nil
}

// isResponseEmptyOk reports whether an absent "data" field in the
// response should be treated as the empty zero value rather than an
// error. Array and aliased-RawMessage responses are tolerant; typed
// struct responses are strict.
func isResponseEmptyOk(endpt endpoint) bool {
	ret := endpt.Info.Returns
	if ret == nil {
		return true
	}

	// The schema's own "optional" flag on the returns object means the
	// endpoint may legitimately return no data at all (e.g. UpdateUsersToken
	// only returns a value when regenerate=true) — honor it before the
	// shape-based checks below, which would otherwise treat a populated
	// object schema as always-required.
	if isOptional(ret) {
		return true
	}

	if ret.Type == schemaTypeArray {
		return true
	}
	// Aliased RawMessage = anything not a populated object/array.
	if ret.Type != schemaTypeObject || len(ret.Properties) == 0 {
		return true
	}

	return false
}

// zeroReturnExpr returns the leading expression for an error-only or
// "(nil, ...)" return statement. For methods that return only an
// error it returns ""; for methods that return a (T, error) it
// returns "nil,".
func zeroReturnExpr(respGo string) string {
	if respGo == "" {
		return ""
	}

	return "nil,"
}

// buildPathExpression returns a Go expression that evaluates to the
// fully-substituted endpoint path at runtime. Each path parameter is
// escaped via url.PathEscape before substitution to prevent path
// traversal (e.g. a caller passing vmid="100/../../etc" would otherwise
// corrupt the constructed URL).
func buildPathExpression(endpt endpoint) string {
	if len(endpt.PathParams) == 0 {
		return strconvQuote(endpt.Path)
	}

	// Replace each {name} with %s in the format string.
	fmtPath := endpt.Path

	args := make([]string, 0, len(endpt.PathParams))

	for _, pathParam := range endpt.PathParams {
		fmtPath = strings.Replace(fmtPath, "{"+pathParam+"}", "%s", 1)
		args = append(args, "url.PathEscape("+goIdentSafe(camelize(pathParam))+")")
	}

	return fmt.Sprintf("fmt.Sprintf(%s, %s)", strconvQuote(fmtPath), strings.Join(args, ", "))
}

// strconvQuote is a tiny helper that returns a Go-quoted string
// literal for str. We use this instead of strconv.Quote to avoid
// pulling in the strconv import in the generator output (we only
// quote ASCII-safe paths from the spec).
func strconvQuote(str string) string {
	return "\"" + strings.ReplaceAll(str, "\"", "\\\"") + "\""
}

// goTypeFor maps a JSON-schema type to a Go type. Unknown shapes fall
// back to json.RawMessage so the generator stays total.
func goTypeFor(objSchema *schema) (string, error) {
	if objSchema == nil {
		return "", errNilSchema
	}

	switch objSchema.Type {
	case schemaTypeString:
		return goTypeString, nil
	case schemaTypeInteger:
		return goTypeInt64, nil
	case schemaTypeNumber:
		return goTypeFloat64, nil
	case schemaTypeBoolean:
		return goTypeBool, nil
	case schemaTypeArray:
		if objSchema.Items == nil {
			return "[]" + goTypeRawMessage, nil
		}

		inner, err := goTypeFor(objSchema.Items)
		if err != nil {
			return "[]" + goTypeRawMessage, nil //nolint:nilerr // intentional fallback
		}

		return "[]" + inner, nil
	case schemaTypeObject:
		// Nested objects fall back to raw JSON; emitting nested typed
		// structs recursively would explode the surface area beyond the
		// SW3 scope. Callers can decode further via json.Unmarshal.
		return goTypeRawMessage, nil
	case schemaTypeNull:
		return goTypeRawMessage, nil
	case "":
		return goTypeRawMessage, nil
	default:
		return goTypeRawMessage, nil
	}
}

// responseBoolType rewrites a bool Go type produced by goTypeFor into the
// tolerant client.PVEBool used in response shapes. Scalar "bool" and slice
// "[]bool" are handled; every other type is returned unchanged. Only response
// structs call this — request params keep plain bool so query encoding is
// unaffected.
func responseBoolType(goType string) string {
	switch goType {
	case goTypeBool:
		return "client.PVEBool"
	case "[]" + goTypeBool:
		return "[]client.PVEBool"
	default:
		return goType
	}
}

// responseFloatType rewrites a float Go type produced by goTypeFor into the
// tolerant client.PVEFloat used in response shapes. Scalar "float64" and slice
// "[]float64" are handled; every other type is returned unchanged. Only response
// structs call this — request params keep plain float64 so query encoding is
// unaffected. PVE renders documented numbers inconsistently (notably PSI
// pressure metrics arrive as strings), so a plain float64 fails to decode real
// payloads.
func responseFloatType(goType string) string {
	switch goType {
	case goTypeFloat64:
		return "client.PVEFloat"
	case "[]" + goTypeFloat64:
		return "[]client.PVEFloat"
	default:
		return goType
	}
}

// responseIntType rewrites an integer Go type produced by goTypeFor into the
// tolerant client.PVEInt used in response shapes. Scalar "int64" and slice
// "[]int64" are handled; every other type is returned unchanged. Only response
// structs call this — request params keep plain int64 so query encoding is
// unaffected. PVE renders documented integers inconsistently (notably the
// firewall rule position arrives as a string), so a plain int64 fails to
// decode real payloads.
func responseIntType(goType string) string {
	switch goType {
	case goTypeInt64:
		return "client.PVEInt"
	case "[]" + goTypeInt64:
		return "[]client.PVEInt"
	default:
		return goType
	}
}

// isOptional reports whether a schema's optional flag is truthy. The
// upstream spec encodes it as either the integer 1 or the string "1";
// any other shape (absent, 0, "0", null, "") means required.
func isOptional(objSchema *schema) bool {
	if objSchema == nil || len(objSchema.Optional) == 0 {
		return false
	}

	var asInt int

	err := json.Unmarshal(objSchema.Optional, &asInt)
	if err == nil {
		return asInt == 1
	}

	var asStr string

	err = json.Unmarshal(objSchema.Optional, &asStr)
	if err == nil {
		return asStr == "1" || strings.EqualFold(asStr, "true")
	}

	var asBool bool

	err = json.Unmarshal(objSchema.Optional, &asBool)
	if err == nil {
		return asBool
	}

	return false
}

// slotFamilyNameRe splits a property name into an alphabetic stem and a
// trailing numeric suffix (e.g. "dev12" -> "dev", "12"). Used by
// slotFamilyStems and isSlotFamilyMember to detect numbered-slot families in
// RETURNS schemas.
var slotFamilyNameRe = regexp.MustCompile(`^([a-z][a-z]*)([0-9]+)$`)

// slotFamilyStems returns the set of stems that occur with two or more
// distinct numeric suffixes, including a "0" suffix, among names. The PVE
// apidoc enumerates numbered-slot response properties (dev0..dev255,
// mp0..mp255, net0..net31, unused0..unused255, ...) as concrete instances
// without ever marking them "optional", even though a real guest config
// only ever populates a handful of a family's slots. Every genuine PVE slot
// family is zero-indexed, so two guards keep this from misfiring:
//
//   - Requiring two or more distinct suffixes for the same stem — rather
//     than matching any single "word+digits" name — keeps genuinely scalar
//     fields that happen to end in a digit (e.g. "sha256", "smbios1") out of
//     the heuristic: those stems appear at most once per RETURNS schema and
//     so never form a family.
//   - Requiring a "0" suffix specifically excludes small fixed-cardinality
//     groups that are not slot families, such as the AD/LDAP realm config's
//     "server1"/"server2" (primary/fallback server address) properties,
//     which start at 1 and where the apidoc already marks "server1" required
//     on creation.
func slotFamilyStems(names []string) map[string]bool {
	suffixesByStem := map[string]map[string]bool{}

	for _, name := range names {
		match := slotFamilyNameRe.FindStringSubmatch(name)
		if match == nil {
			continue
		}

		stem, suffix := match[1], match[2]
		if suffixesByStem[stem] == nil {
			suffixesByStem[stem] = map[string]bool{}
		}

		suffixesByStem[stem][suffix] = true
	}

	families := map[string]bool{}

	for stem, suffixes := range suffixesByStem {
		if len(suffixes) >= 2 && suffixes["0"] {
			families[stem] = true
		}
	}

	return families
}

// isSlotFamilyMember reports whether name is a concrete instance of one of
// the numbered-slot families in families (as produced by slotFamilyStems).
func isSlotFamilyMember(name string, families map[string]bool) bool {
	match := slotFamilyNameRe.FindStringSubmatch(name)
	if match == nil {
		return false
	}

	return families[match[1]]
}

// escapeDoc strips characters that break Go doc comments (mainly
// trailing whitespace and embedded newlines).
func escapeDoc(str string) string {
	str = strings.ReplaceAll(str, "\r\n", " ")
	str = strings.ReplaceAll(str, "\n", " ")
	str = strings.ReplaceAll(str, "\t", " ")

	return strings.TrimSpace(str)
}

// writeIfChanged writes data to path only when the existing content
// differs. This is a quality-of-life improvement for editor watchers
// and also keeps mtimes stable across no-op generator runs.
func writeIfChanged(path string, data []byte) error {
	existing, err := os.ReadFile(path)
	if err == nil && bytes.Equal(existing, data) {
		return nil
	}

	err = os.WriteFile(path, data, filePerm)
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}

	return nil
}
