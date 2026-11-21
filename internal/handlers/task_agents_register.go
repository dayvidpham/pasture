// Package handlers — task_agents_register.go
//
// Handler for `pasture task agents register`.
//
// Surface:
//
//	pasture task agents register human    --name NAME [--contact CONTACT]
//	pasture task agents register software --name NAME --version VERSION [--source SOURCE]
//	pasture task agents register ml       --role ROLE --provider PROVIDER --model MODEL
//
// Registration is the ONLY way a fresh user can obtain an author identity for
// `pasture task comment add`; that command deliberately never creates identities
// implicitly. The created agent's wire-format ID is printed (via the same
// formatter as `pasture task agents show`) so it can be copied straight into
// `--author`.
//
// The namespace comes from the global --namespace flag and is resolved exactly
// like task creation (internal/tasks.ResolveNamespace), so an agent and the
// tasks it authors share one project namespace by default.
//
// Duplicate policy. The provenance registration calls
// (RegisterHumanAgent / RegisterSoftwareAgent / RegisterMLAgent) always mint a
// fresh UUIDv7 and the schema carries no unique constraint over the
// registration fields, so nothing at the store layer stops a repeated
// registration from creating a second identity that splits one author's
// comment history across two IDs. This handler therefore treats the full
// registration tuple plus the resolved namespace as the duplicate key, looks
// for an existing exact match before writing, and refuses with the existing
// ID rather than creating a duplicate or silently reusing one. The check is
// advisory under concurrent registrations (the store offers no atomic
// insert-if-absent primitive), which is why the error names the existing ID
// instead of pretending the write was conditional.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/dayvidpham/provenance"

	"github.com/dayvidpham/pasture/internal/dbconn"
	pasterrors "github.com/dayvidpham/pasture/internal/errors"
	"github.com/dayvidpham/pasture/internal/formatters"
	"github.com/dayvidpham/pasture/internal/tasks"
	"github.com/dayvidpham/pasture/internal/types"
	"github.com/dayvidpham/pasture/pkg/protocol"
)

// AgentRegisterKind names the PROV-O agent kind a registration targets.
type AgentRegisterKind string

const (
	// AgentRegisterHuman registers a HumanAgent (name + optional contact).
	AgentRegisterHuman AgentRegisterKind = "human"
	// AgentRegisterSoftware registers a SoftwareAgent (name + version + optional source).
	AgentRegisterSoftware AgentRegisterKind = "software"
	// AgentRegisterML registers an MLAgent (role + provider + model).
	AgentRegisterML AgentRegisterKind = "ml"
)

// TaskAgentRegisterInput captures the inputs for `pasture task agents register`.
// Only the fields relevant to Kind are read; the rest stay empty.
type TaskAgentRegisterInput struct {
	DBPath    string
	Namespace string // explicit override; "" → ResolveNamespace default
	Kind      AgentRegisterKind

	// Human
	Name    string
	Contact string

	// Software
	Version string
	Source  string

	// ML
	Role     string
	Provider string
	Model    string
}

// TaskAgentsRegister registers a new agent of the requested kind and prints its
// wire-format ID. Returns the standard (exitCode, error) tuple.
func TaskAgentsRegister(w io.Writer, in TaskAgentRegisterInput, format types.OutputFormat) (int, error) {
	return TaskAgentsRegisterContext(context.Background(), w, in, format)
}

// TaskAgentsRegisterContext carries cancellation through catalog refresh and store opening.
// The existing registration SQL itself is context-free and may finish after cancellation.
func TaskAgentsRegisterContext(ctx context.Context, w io.Writer, in TaskAgentRegisterInput, format types.OutputFormat) (int, error) {
	switch in.Kind {
	case AgentRegisterHuman:
		return registerHumanAgent(w, in, format)
	case AgentRegisterSoftware:
		return registerSoftwareAgent(w, in, format)
	case AgentRegisterML:
		return registerMLAgent(ctx, w, in, format, defaultModelCatalog())
	default:
		return agentRegisterValidation(
			fmt.Sprintf("Unknown agent kind %q.", in.Kind),
			"The kind tells us whether to create a human, software, or machine-learning author identity, and this value isn't one of them.",
			"1. Pass one of the supported kinds:\n"+
				"     pasture task agents register human    --name <name>\n"+
				"     pasture task agents register software --name <name> --version <version>\n"+
				"     pasture task agents register ml       --role <role> --provider <provider> --model <model>",
			nil,
		)
	}
}

func registerHumanAgent(w io.Writer, in TaskAgentRegisterInput, format types.OutputFormat) (int, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return agentRegisterValidation(
			"A name is required to register a human agent.",
			"The --name flag was missing or empty, and a human identity needs a display name.",
			"1. Pass a name with --name:\n"+
				"     pasture task agents register human --name \"Ada Lovelace\"\n"+
				"2. Optionally add contact details:\n"+
				"     pasture task agents register human --name \"Ada Lovelace\" --contact ada@example.com",
			nil,
		)
	}
	ns, code, err := resolveAgentNamespace(in.Namespace)
	if err != nil {
		return code, err
	}
	tr, err := tasks.OpenTaskTracker(in.DBPath)
	if err != nil {
		return pasterrors.ExitCode(err), err
	}
	defer tr.Close()

	if code, err := rejectDuplicateAgent(in.DBPath, ns, in); err != nil {
		return code, err
	}

	agent, err := tr.RegisterHumanAgent(ns, name, strings.TrimSpace(in.Contact))
	if err != nil {
		return agentRegisterStoreError("human", err)
	}
	return printRegisteredAgent(w, formatters.AgentEntry{
		AgentId:       agent.ID.String(),
		Kind:          agent.Kind.String(),
		Name:          agent.Name,
		AutomatonRole: protocol.AutomatonRoleNone,
		PastureRole:   protocol.PastureRoleNone,
	}, format)
}

func registerSoftwareAgent(w io.Writer, in TaskAgentRegisterInput, format types.OutputFormat) (int, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return agentRegisterValidation(
			"A name is required to register a software agent.",
			"The --name flag was missing or empty, and a software identity needs a name.",
			"1. Pass a name with --name:\n"+
				"     pasture task agents register software --name \"pasture-cli\" --version \"0.0.13\"",
			nil,
		)
	}
	version := strings.TrimSpace(in.Version)
	if version == "" {
		return agentRegisterValidation(
			"A version is required to register a software agent.",
			"The --version flag was missing or empty. A software identity records which build it is, so an empty version would be ambiguous.",
			"1. Pass the software version with --version:\n"+
				"     pasture task agents register software --name \"pasture-cli\" --version \"0.0.13\"\n"+
				"2. Optionally record where the software comes from:\n"+
				"     pasture task agents register software --name \"pasture-cli\" --version \"0.0.13\" --source \"github.com/dayvidpham/pasture\"",
			nil,
		)
	}
	ns, code, err := resolveAgentNamespace(in.Namespace)
	if err != nil {
		return code, err
	}
	tr, err := tasks.OpenTaskTracker(in.DBPath)
	if err != nil {
		return pasterrors.ExitCode(err), err
	}
	defer tr.Close()

	if code, err := rejectDuplicateAgent(in.DBPath, ns, in); err != nil {
		return code, err
	}

	agent, err := tr.RegisterSoftwareAgent(ns, name, version, strings.TrimSpace(in.Source))
	if err != nil {
		return agentRegisterStoreError("software", err)
	}
	return printRegisteredAgent(w, formatters.AgentEntry{
		AgentId:       agent.ID.String(),
		Kind:          agent.Kind.String(),
		Name:          agent.Name,
		AutomatonRole: protocol.AutomatonRoleNone,
		PastureRole:   protocol.PastureRoleNone,
	}, format)
}

func registerMLAgent(ctx context.Context, w io.Writer, in TaskAgentRegisterInput, format types.OutputFormat, catalog modelCatalog) (int, error) {
	roleText := strings.TrimSpace(in.Role)
	if roleText == "" {
		return agentRegisterValidation(
			"A role is required to register a machine-learning agent.",
			"The --role flag was missing or empty. The role records what part the model plays (architect, supervisor, worker, or reviewer).",
			"1. Pass the role with --role:\n"+
				"     pasture task agents register ml --role worker --provider anthropic --model claude-opus-4-6\n"+
				"2. Valid roles: "+listRoleWireValues(),
			nil,
		)
	}
	var role provenance.Role
	if err := role.UnmarshalText([]byte(roleText)); err != nil {
		return agentRegisterValidation(
			fmt.Sprintf("%q isn't a recognised role for a machine-learning agent.", roleText),
			"The role must name one of the protocol roles.",
			"1. Pass one of the supported roles (case-sensitive):\n"+
				"     "+listRoleWireValues()+"\n"+
				"2. For example:\n"+
				"     pasture task agents register ml --role worker --provider anthropic --model claude-opus-4-6",
			err,
		)
	}

	providerText := in.Provider
	if providerText == "" {
		return agentRegisterValidation(
			"A provider is required to register a machine-learning agent.",
			"The --provider flag was missing or empty. The provider names which organisation publishes the model.",
			"1. Pass the provider with --provider:\n"+
				"     pasture task agents register ml --role worker --provider anthropic --model claude-opus-4-6\n"+
				"2. For a verified uncatalogued pair, use pasture models allow --provider <provider> --model <model>.",
			nil,
		)
	}
	provider := provenance.Provider(providerText)

	modelText := in.Model
	if modelText == "" {
		return agentRegisterValidation(
			"A model is required to register a machine-learning agent.",
			"The --model flag was missing or empty. The model names which model the agent runs.",
			"1. Pass the model with --model:\n"+
				"     pasture task agents register ml --role worker --provider anthropic --model claude-opus-4-6\n"+
				"2. For a verified uncatalogued pair, use pasture models allow --provider <provider> --model <model>.",
			nil,
		)
	}
	if err := validateModelPair(providerText, modelText); err != nil {
		return agentRegisterValidation(
			err.Error(), "Provider and model must be exact base identities.",
			"Use pasture task agents register ml with separate --provider and --model flags without whitespace or #variant.", err,
		)
	}
	model := provenance.ModelID(modelText)
	if err := catalog.admit(ctx, providerText, modelText); err != nil {
		return agentRegisterValidation(
			fmt.Sprintf("The model %q isn't known for provider %q.", modelText, providerText),
			err.Error(),
			fmt.Sprintf("Run pasture models refresh, or explicitly admit the verified exact identity with pasture models allow --provider %q --model %q; then retry registration.", providerText, modelText),
			err,
		)
	}

	ns, code, err := resolveAgentNamespace(in.Namespace)
	if err != nil {
		return code, err
	}
	tr, err := tasks.OpenTaskTrackerContext(ctx, in.DBPath)
	if err != nil {
		return pasterrors.ExitCode(err), err
	}
	defer tr.Close()

	registrar, ok := tr.(provenance.AdmittedMLAgentRegistrarContext)
	if !ok {
		se := &pasterrors.StructuredError{
			Category: pasterrors.CategoryConfig,
			What:     "Couldn't register an admitted machine-learning agent with the caller's context.",
			Why:      "The configured task store does not implement AdmittedMLAgentRegistrarContext.",
			Where:    "Registering an author identity (internal/handlers/task_agents_register.go in registerMLAgent).",
			Impact:   "No author identity was created.",
			Fix:      "Use a Pasture and Provenance release providing AdmittedMLAgentRegistrarContext.",
		}
		return pasterrors.ExitCode(se), se
	}

	if err := ctx.Err(); err != nil {
		return agentRegisterStoreError("machine-learning", err)
	}
	agent, err := registrar.RegisterAdmittedMLAgentContext(ctx, ns, role, provider, model)
	if err != nil {
		var dupErr *provenance.DuplicateMLAgentError
		if errors.As(err, &dupErr) {
			return agentRegisterDuplicate(dupErr.ExistingID.String(), AgentRegisterML)
		}
		return agentRegisterStoreError("machine-learning", err)
	}
	return printRegisteredAgent(w, formatters.AgentEntry{
		AgentId:       agent.ID.String(),
		Kind:          agent.Kind.String(),
		Name:          fmt.Sprintf("%s / %s", role, model),
		AutomatonRole: protocol.AutomatonRoleNone,
		PastureRole:   protocol.PastureRoleNone,
	}, format)
}

// printRegisteredAgent renders the just-created identity. It reuses the
// `agents show` formatter so the printed ID has exactly the same shape the user
// will later paste into `--author`.
func printRegisteredAgent(w io.Writer, entry formatters.AgentEntry, format types.OutputFormat) (int, error) {
	out, err := formatters.FormatAgentEntry(entry, format)
	if err != nil {
		return pasterrors.ExitCode(err), err
	}
	fmt.Fprintln(w, out)
	return 0, nil
}

func resolveAgentNamespace(explicit string) (string, int, error) {
	ns, err := tasks.ResolveNamespace(explicit)
	if err != nil {
		return "", pasterrors.ExitCode(err), err
	}
	return ns, 0, nil
}

// rejectDuplicateAgent refuses a registration whose key already exists. It
// returns (0, nil) when no match is found, and the actionable duplicate error
// otherwise.
func rejectDuplicateAgent(dbPath, namespace string, in TaskAgentRegisterInput) (int, error) {
	return rejectDuplicateAgentContext(context.Background(), dbPath, namespace, in)
}

func rejectDuplicateAgentContext(ctx context.Context, dbPath, namespace string, in TaskAgentRegisterInput) (int, error) {
	existing, err := findDuplicateAgentIDContext(ctx, dbPath, namespace, in)
	if err != nil {
		return agentRegisterLookupError(err)
	}
	if existing != "" {
		return agentRegisterDuplicate(existing, in.Kind)
	}
	return 0, nil
}

// findDuplicateAgentIDContext returns the wire-format ID of an existing agent whose
// registration tuple and namespace exactly match the requested one, or "" when
// none exists. The namespace is compared on the parsed AgentID rather than in
// SQL so a namespace containing LIKE wildcards cannot over-match.
func findDuplicateAgentIDContext(ctx context.Context, dbPath, namespace string, in TaskAgentRegisterInput) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := dbPath
	if path == "" {
		path = tasks.DefaultDBPath()
	}
	db, err := dbconn.OpenReadOnlyDB(path)
	if err != nil {
		return "", err
	}
	defer db.Close()

	var query string
	var args []any
	switch in.Kind {
	case AgentRegisterHuman:
		query = `SELECT a.id FROM agents a JOIN agents_human h ON h.agent_id = a.id
		         WHERE h.name = ? AND h.contact = ?`
		args = []any{strings.TrimSpace(in.Name), strings.TrimSpace(in.Contact)}
	case AgentRegisterSoftware:
		query = `SELECT a.id FROM agents a JOIN agents_software s ON s.agent_id = a.id
		         WHERE s.name = ? AND s.version = ? AND s.source = ?`
		args = []any{strings.TrimSpace(in.Name), strings.TrimSpace(in.Version), strings.TrimSpace(in.Source)}
	case AgentRegisterML:
		query = `SELECT a.id FROM agents a
		         JOIN agents_ml ml ON ml.agent_id = a.id
		         JOIN roles r ON r.id = ml.role_id
		         JOIN ml_models m ON m.id = ml.model_id
		         JOIN providers p ON p.id = m.provider_id
		         WHERE r.name = ? AND p.name = ? AND m.name = ?`
		args = []any{strings.TrimSpace(in.Role), in.Provider, in.Model}
	default:
		return "", nil
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		agentID, perr := provenance.ParseAgentID(id)
		if perr != nil {
			continue
		}
		if agentID.Namespace == namespace {
			return id, nil
		}
	}
	return "", rows.Err()
}

// agentRegisterDuplicate builds the refusal for a registration that already
// exists. It names the existing ID and how to reuse it; it never reuses the
// identity on the user's behalf.
func agentRegisterDuplicate(existingID string, kind AgentRegisterKind) (int, error) {
	se := &pasterrors.StructuredError{
		Category: pasterrors.CategoryValidation,
		What:     fmt.Sprintf("An identical %s agent is already registered as %q.", agentRegisterKindLabel(kind), existingID),
		Why: "Registering the same details again would mint a second ID for the same author, " +
			"splitting that author's comment history across two identities.",
		Where:  "Registering an author identity (internal/handlers/task_agents_register.go).",
		Impact: "No new identity was created; the existing one is unchanged.",
		Fix: "1. Reuse the existing identity where an author is required:\n" +
			"     pasture task comment add <task-id> \"<text>\" --author " + existingID + "\n" +
			"2. Or inspect it:\n" +
			"     pasture task agents show " + existingID + "\n" +
			"3. If you meant a different author, change the registration details so it is distinct.",
	}
	return pasterrors.ExitCode(se), se
}

// agentRegisterLookupError wraps a failure to read the registry while checking
// for a duplicate.
func agentRegisterLookupError(err error) (int, error) {
	se := &pasterrors.StructuredError{
		Category: pasterrors.CategoryStorage,
		What:     "Couldn't check whether this author is already registered.",
		Why:      "Reading the agent registry to look for an existing match failed.",
		Where:    "Registering an author identity (internal/handlers/task_agents_register.go).",
		Impact:   "No author identity was created.",
		Fix: "1. Confirm the store is readable:\n" +
			"     pasture task agents list\n" +
			"2. Retry the registration once the store is healthy.",
		Cause: err,
	}
	return pasterrors.ExitCode(se), se
}

func agentRegisterKindLabel(kind AgentRegisterKind) string {
	switch kind {
	case AgentRegisterHuman:
		return "human"
	case AgentRegisterSoftware:
		return "software"
	case AgentRegisterML:
		return "machine-learning"
	default:
		return string(kind)
	}
}

// agentRegisterValidation builds a CategoryValidation error for a bad or
// missing registration input.
func agentRegisterValidation(what, why, fix string, cause error) (int, error) {
	se := &pasterrors.StructuredError{
		Category: pasterrors.CategoryValidation,
		What:     what,
		Why:      why,
		Where:    "Registering an author identity (internal/handlers/task_agents_register.go).",
		Impact:   "No author identity was created, so there is no new ID to use with `pasture task comment add --author`.",
		Fix:      fix,
		Cause:    cause,
	}
	return pasterrors.ExitCode(se), se
}

// agentRegisterStoreError wraps a tracker registration failure.
func agentRegisterStoreError(kind string, err error) (int, error) {
	se := &pasterrors.StructuredError{
		Category: pasterrors.CategoryStorage,
		What:     fmt.Sprintf("The %s agent couldn't be registered.", kind),
		Why:      "The store rejected the registration. The most likely causes are listed under \"How to fix\" below.",
		Where:    "Writing the new author identity (internal/handlers/task_agents_register.go).",
		Impact:   "No author identity was created, so there is no new ID to use with `pasture task comment add --author`.",
		Fix: "1. Confirm the --db path is writable and points at a valid store:\n" +
			"     pasture task agents list\n" +
			"2. For a machine-learning agent, confirm the provider and model are known:\n" +
			"     pasture task agents register ml --role worker --provider <provider> --model <model>\n" +
			"3. Re-run the registration after fixing the underlying cause.",
		Cause: err,
	}
	return pasterrors.ExitCode(se), se
}

// listRoleWireValues renders the valid Role wire values for help and errors.
func listRoleWireValues() string {
	values := make([]string, 0, 5)
	for r := provenance.RoleHuman; r <= provenance.RoleReviewer; r++ {
		values = append(values, r.String())
	}
	return strings.Join(values, ", ")
}

// listProviderModels renders the known models for one provider as ready-to-run
// `--model` values.
func listProviderModels(registry provenance.ModelRegistry, provider provenance.Provider) string {
	models := registry.ModelsByProvider(provider)
	values := make([]string, 0, len(models))
	for _, m := range models {
		values = append(values, string(m.Name))
	}
	sort.Strings(values)
	return strings.Join(values, ", ")
}
