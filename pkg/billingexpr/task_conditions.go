package billingexpr

import (
	"fmt"
	"maps"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
)

// The original expression is always type-checked without this private symbol.
// The second program reads precomputed booleans in place of request probes.
// Both programs are cached by the original expression, independent of users.
const taskConditionsKey = "__task_request_conditions"

type taskConditionCompiler struct {
	env        map[string]any
	conditions []*vm.Program
	err        error
}

func (entry *cachedEntry) compileTaskConditions(body string, version int) error {
	compiler := &taskConditionCompiler{env: getCompileEnv(version)}
	env := maps.Clone(compiler.env)
	env[taskConditionsKey] = []bool{}
	prog, err := expr.Compile(body, expr.Env(env), expr.Patch(compiler), expr.AsFloat64())
	if compiler.err != nil {
		return fmt.Errorf("task request condition: %w", compiler.err)
	}
	if err != nil {
		return fmt.Errorf("task pricing: %w", err)
	}
	if usesRequestProbe(prog.Node()) {
		return fmt.Errorf("task request values must be used in conditions independent of u()")
	}
	entry.taskConditions = compiler.conditions
	entry.taskProgram = prog
	return nil
}

func (c *taskConditionCompiler) Visit(node *ast.Node) {
	if branch, ok := (*node).(*ast.ConditionalNode); ok {
		c.freeze(&branch.Cond)
	}
}

func (c *taskConditionCompiler) freeze(node *ast.Node) {
	if c.err != nil || !usesRequestProbe(*node) {
		return
	}
	// Keep usage-dependent terms live in expressions like
	// header("X-Plan") == "fast" && u("seconds") > 5.
	if ast.Find(*node, func(part ast.Node) bool {
		id, ok := part.(*ast.IdentifierNode)
		return ok && (id.Value == "u" || id.Value == taskConditionsKey)
	}) != nil {
		if binary, ok := (*node).(*ast.BinaryNode); ok {
			switch binary.Operator {
			case "and", "&&", "or", "||":
				c.freeze(&binary.Left)
				c.freeze(&binary.Right)
			}
		}
		return
	}
	predicate, err := expr.Compile((*node).String(), expr.Env(c.env), expr.AsBool())
	if err != nil {
		c.err = err
		return
	}
	ast.Patch(node, &ast.MemberNode{
		Node:     &ast.IdentifierNode{Value: taskConditionsKey},
		Property: &ast.IntegerNode{Value: len(c.conditions)},
	})
	c.conditions = append(c.conditions, predicate)
}

// FreezeTaskConditions also runs when the first usage measurement is pending.
// Never persist request bodies, header values, or the evaluation environment.
func (snap *BillingSnapshot) FreezeTaskConditions(input RequestInput) error {
	entry, err := compileEntryFromCacheByHash(snap.ExprString, snap.ExprHash)
	if err != nil || len(entry.taskConditions) == 0 {
		return err
	}
	env, err := programEnv(TokenParams{}, input, &TraceResult{})
	if err != nil {
		return err
	}
	conditions := make([]bool, len(entry.taskConditions))
	for i, prog := range entry.taskConditions {
		value, err := expr.Run(prog, env)
		if err != nil {
			return fmt.Errorf("task request condition %d: %w", i, err)
		}
		matched, ok := value.(bool)
		if !ok {
			return fmt.Errorf("task request condition %d returned %T", i, value)
		}
		conditions[i] = matched
	}
	snap.TaskConditions = conditions
	return nil
}

func (snap *BillingSnapshot) evaluate(params TokenParams, request RequestInput) (float64, TraceResult, error) {
	entry, err := compileEntryFromCacheByHash(snap.ExprString, snap.ExprHash)
	if err != nil {
		return 0, TraceResult{}, err
	}
	if snap.TaskConditions == nil {
		return runProgram(entry.prog, params, request)
	}
	if entry.taskProgram == nil || len(snap.TaskConditions) != len(entry.taskConditions) {
		return 0, TraceResult{}, fmt.Errorf("task request conditions do not match billing snapshot")
	}
	return runWithConditions(entry.taskProgram, params, request, snap.TaskConditions)
}

// ValidateTaskConditions distinguishes older snapshots from a live preview,
// which can evaluate the original predicates directly against user input.
func (snap *BillingSnapshot) ValidateTaskConditions() error {
	entry, err := compileEntryFromCacheByHash(snap.ExprString, snap.ExprHash)
	if err != nil {
		return err
	}
	if len(entry.taskConditions) != len(snap.TaskConditions) {
		return fmt.Errorf("missing frozen task request conditions")
	}
	return nil
}
