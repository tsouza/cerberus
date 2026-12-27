// Package xcerb holds the xcerb WebAssembly module, the native ClickHouse
// kernels cerberus can call, and what cerberus knows of each one: the versioned
// name it registers under, its ClickHouse signature, and the known answers a
// server must give before cerberus calls it.
//
// The module is built from rust/ by `just rust-build` and committed beside its
// SHA-256 manifest, so building cerberus needs no Rust toolchain.
package xcerb

import (
	"bytes"
	"crypto/sha256"
	_ "embed" // xcerb.wasm
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

//go:embed xcerb.wasm
var module []byte

// digest is the hex SHA-256 of the module.
var digest = func() string {
	sum := sha256.Sum256(module)
	return hex.EncodeToString(sum[:])
}()

// functionHashLength is how many hex digits of the module's digest a function
// name carries. The name keeps two cerberus versions on one server apart; the
// whole digest is checked separately (Kernel.verifyRegistration).
const functionHashLength = 12

// Module returns the WebAssembly module.
func Module() []byte { return bytes.Clone(module) }

// Digest returns the hex SHA-256 of the module, the SHA256_HASH its functions
// are registered with.
func Digest() string { return digest }

// Kernel is one function of the module, as ClickHouse sees it.
type Kernel struct {
	// feature is the ID of the chopt feature that gates the kernel.
	feature   string
	name      string
	export    string
	arguments string
	// row is the ClickHouse type of one known answer's arguments, a tuple.
	row     string
	answers []knownAnswer
}

// Kernels lists the module's kernels.
func Kernels() []Kernel { return []Kernel{HistogramQuantile} }

// Feature is the ID of the chopt feature that gates the kernel.
func (k Kernel) Feature() string { return k.feature }

// Function is the name cerberus calls the kernel by. It carries the module's
// digest, so each cerberus build calls the module it embeds, and servers can
// hold the functions of two builds side by side during an upgrade.
func (k Kernel) Function() string { return k.name + "_" + digest[:functionHashLength] }

// Export is the name the module exports the kernel under.
func (k Kernel) Export() string { return k.export }

// functionsTable lists a server's functions, WebAssembly UDFs included. Any
// user may read it, and create_query carries the digest ClickHouse verified
// the module against when it registered the function.
const functionsTable = "functions"

// Canary is the fleet canary that checks the kernel, named after its feature:
// the server registers this build's function, and the function answers its
// known inputs bit for bit. refused is told why a server fails it
// (chclient.KernelCheck.Refused).
func (k Kernel) Canary(refused func(chclient.FleetNode, error)) chclient.FleetCanary {
	registration, registrationArgs := k.registrationQuery()
	answers, answersArgs := k.answersQuery()
	return chclient.KernelCanary(k.feature, chclient.KernelCheck{
		Feature: k.feature,
		Steps: []chclient.KernelStep{
			{SQL: registration, Args: registrationArgs, Verify: func(readings []string) error {
				return k.verifyRegistration(readings[0])
			}},
			{SQL: answers, Args: answersArgs, Settings: callBounds(), Verify: func(readings []string) error {
				if err := k.verifyRegistration(readings[0]); err != nil {
					return err
				}
				return k.verifyAnswers(readings[1])
			}},
		},
		Refused: refused,
	})
}

// callBounds are the settings a query calls a kernel with (internal/engine's
// applyNativeKernelBounds). The self-check carries them too, so a server whose
// settings profile refuses one gets no kernel.
func callBounds() map[string]any {
	return map[string]any{
		chclient.SettingWebAssemblyMaxInputBlockSize: chplan.NativeKernelMaxBlockRows,
		chclient.SettingWebAssemblyMaxFuel:           chplan.NativeKernelMaxFuel,
	}
}

// serverIdentity selects the two columns that name the server that answers.
func serverIdentity() []chsql.Frag {
	return []chsql.Frag{
		chsql.Call("toString", chsql.Call("serverUUID")),
		chsql.Call("version"),
	}
}

// registration selects the statement the kernel's function was created with, or
// the empty string on a server without it.
func (k Kernel) registration() *chsql.QueryBuilder {
	return chsql.NewQuery().
		Select(chsql.Call("arrayStringConcat", chsql.Call("groupArray", chsql.Col("create_query")))).
		From(chsql.Qual("system", functionsTable)).
		Where(chsql.Eq(chsql.Col("name"), chsql.InlineLit(k.Function())))
}

// registrationQuery returns the statement that reads the kernel's registration:
// one row of three strings, the server's identity, its version and the
// registration verifyRegistration checks. It succeeds on a server without the
// function.
func (k Kernel) registrationQuery() (string, []any) {
	return chsql.NewQuery().
		Select(serverIdentity()...).
		Select(chsql.ScalarSubquery(k.registration())).
		Build()
}

// answersQuery returns the statement that runs the kernel over its known
// answers: registrationQuery's row and, last, the answers verifyAnswers
// checks. Reading both in one statement ties them to one server however a load
// balancer routes it. It fails on a server without the function.
func (k Kernel) answersQuery() (string, []any) {
	const row, value = "row", "value"
	arguments := make([]chsql.Frag, 0, len(k.answers[0].arguments))
	for i := range k.answers[0].arguments {
		arguments = append(arguments, chsql.Call("tupleElement", chsql.BareIdent(row), chsql.InlineLit(i+1)))
	}
	bits := chsql.Lambda1(value, chsql.Call("leftPad",
		chsql.Call("hex", chsql.Call("reinterpretAsUInt64", chsql.BareIdent(value))),
		chsql.InlineLit(valueHexDigits), chsql.InlineLit("0")))
	answer := chsql.Call("arrayStringConcat",
		chsql.Call("arrayMap", bits, chsql.Call(k.Function(), arguments...)), chsql.InlineLit(valueSeparator))
	rows := make([]chsql.Frag, 0, len(k.answers))
	for _, a := range k.answers {
		rows = append(rows, a.frag())
	}
	return chsql.NewQuery().
		Select(serverIdentity()...).
		Select(
			chsql.ScalarSubquery(k.registration()),
			chsql.Call("arrayStringConcat",
				chsql.Call("arrayMap", chsql.Lambda1(row, answer), chsql.Cast(chsql.Array(rows...), "Array("+k.row+")")),
				chsql.InlineLit(rowSeparator)),
		).
		Build()
}

// valueHexDigits is the width of a Float64's bits in hex.
const valueHexDigits = 16

// The separators answersQuery joins the answers with: the bits of one row's
// values, and the rows.
const (
	valueSeparator = ","
	rowSeparator   = ";"
)

// verifyRegistration reports why the function a server registers is not this
// build's kernel, or nil when it is.
func (k Kernel) verifyRegistration(registration string) error {
	if registration == "" {
		return fmt.Errorf("the server has no function %s", k.Function())
	}
	for _, clause := range []string{
		k.arguments,
		fmt.Sprintf(":: '%s'", k.export),
		"ABI BUFFERED_V1",
		"DETERMINISTIC",
		fmt.Sprintf("SHA256_HASH '%s'", digest),
		"serialization_format = 'RowBinary'",
	} {
		if !strings.Contains(registration, clause) {
			return fmt.Errorf("the function %s is registered without %s", k.Function(), clause)
		}
	}
	return nil
}

// verifyAnswers reports the first known answer got does not match, compared bit
// for bit, or nil when every one matches.
func (k Kernel) verifyAnswers(got string) error {
	rows := strings.Split(got, rowSeparator)
	if len(rows) != len(k.answers) {
		return fmt.Errorf("the function %s answered %d of %d known rows", k.Function(), len(rows), len(k.answers))
	}
	for i, a := range k.answers {
		if want := a.bits(); rows[i] != want {
			return fmt.Errorf("the function %s answered %q for the known row %d; want %q", k.Function(), rows[i], i, want)
		}
	}
	return nil
}
