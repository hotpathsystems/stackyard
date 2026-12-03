package render

import (
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

const (
	// celCostLimit and celInterruptFrequency keep a huge object or a
	// pathological rule from stalling a reconcile.
	celCostLimit          = 1_000_000
	celInterruptFrequency = 100
)

// celStrings are the string variables a rule sees besides object. There is no
// namespace: CEL reserves the word; use object.metadata.namespace (defaulted
// and fenced to the environment namespace before rules run).
var celStrings = []string{"environment", "system", "previewHost", "previewDomain"}

var celEnv = func() *cel.Env {
	opts := []cel.EnvOption{ext.Strings(), cel.Variable("object", cel.MapType(cel.StringType, cel.DynType))}
	for _, n := range celStrings {
		opts = append(opts, cel.Variable(n, cel.StringType))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		panic(err)
	}
	return env
}()

// CustomKind is one ChartPolicy custom kind, compiled for render.
type CustomKind struct {
	Rules    []CustomRule
	Unusable string // non-empty: every object of the kind is refused with this reason (CRD missing, cluster-scoped...)
}

// CustomRule is one compiled rule; Message is shown when it fails.
type CustomRule struct {
	Message string
	prog    cel.Program
}

// CompileCustomKind compiles k's rules; the error names the rule index and the CEL issue.
func CompileCustomKind(k v1.CustomKind) (CustomKind, error) {
	out := CustomKind{Rules: make([]CustomRule, len(k.Rules))}
	for i, r := range k.Rules {
		prog, err := compileBool(r.Expression)
		if err != nil {
			return CustomKind{}, fmt.Errorf("rule %d: %w", i, err)
		}
		out.Rules[i] = CustomRule{Message: r.Message, prog: prog}
	}
	return out, nil
}

func compileBool(expr string) (cel.Program, error) {
	ast, iss := celEnv.Compile(expr)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("must evaluate to bool, not %s", ast.OutputType())
	}
	return celEnv.Program(ast, cel.CostLimit(celCostLimit), cel.InterruptCheckFrequency(celInterruptFrequency))
}

func evalBool(p cel.Program, vars map[string]any) (bool, error) {
	out, _, err := p.Eval(vars)
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("result is %T, not bool", out.Value())
	}
	return b, nil
}

// ReadyCheck is a compiled CustomKind.Ready expression.
type ReadyCheck struct{ prog cel.Program }

// CompileReady compiles expr; "" returns (nil, nil).
func CompileReady(expr string) (*ReadyCheck, error) {
	if expr == "" {
		return nil, nil
	}
	prog, err := compileBool(expr)
	if err != nil {
		return nil, err
	}
	return &ReadyCheck{prog}, nil
}

// Ready evaluates rc on a live object; a nil rc applies the default: ready when the
// object has no status.conditions entry of type "Ready", or that entry's status is "True".
func (rc *ReadyCheck) Ready(obj map[string]any) (bool, error) {
	if rc == nil {
		return defaultReady(obj), nil
	}
	vars := map[string]any{"object": obj}
	for _, n := range celStrings {
		vars[n] = ""
	}
	return evalBool(rc.prog, vars)
}

func defaultReady(obj map[string]any) bool {
	status, _ := obj["status"].(map[string]any)
	conds, _ := status["conditions"].([]any)
	for _, c := range conds {
		if m, _ := c.(map[string]any); m["type"] == "Ready" {
			return m["status"] == "True"
		}
	}
	return true
}
