package main

import (
	"slices"
	"strings"

	"github.com/tdewolff/parse/v2/js"
)

// The `_tcl` player variants hide the `set("alr", "yes")` call behind a string
// pool indexed with XOR offsets, for example
// `a[g.d[e ^ 2713]](g.d[e ^ 248], g.d[e ^ 3560])`, so the plain call is never
// found. This file mirrors the solver yt-dlp/ejs 0.9.0 extracts for them
// (src/yt/solver/nsig.ts, commit 1c493d6 "Add support for `tcl` variants (#77)",
// Unlicense). Function names keep the upstream ones after the `player` prefix.

// playerSolver is the function that builds the player's URL object, with the
// extra arguments or the assignment (code) it needs before the call.
type playerSolver struct {
	callee js.IExpr
	args   []float64
	code   string
}

// playerPool holds what identifies the hidden call in a player's string pool:
// the position of "set", of "set" XOR "alr" and of "alr" XOR "yes".
type playerPool [3]float64

// playerFunction is a named function defined by a top-level statement.
type playerFunction struct {
	name js.IExpr
	body []js.IStmt
}

// playerExtractArray finds the string pool among the first 30 statements
// (extractArray in nsig.ts): an array of more than 500 strings or a string
// literal split by a literal.
func playerExtractArray(statements []js.IStmt) *playerPool {
	if len(statements) > 30 {
		statements = statements[:30]
	}
	for _, statement := range statements {
		for _, expression := range playerExpressions(statement) {
			var pool []string
			switch value := ungroupPlayer(expression).(type) {
			case *js.ArrayExpr:
				if len(value.List) > 500 {
					pool = make([]string, len(value.List))
					for i, element := range value.List {
						if !element.Spread {
							pool[i], _ = playerString(element.Value)
						}
					}
				}
			case *js.CallExpr:
				object, property, _, ok := playerMember(value.X)
				if !ok || len(value.Args.List) != 1 || value.Args.List[0].Rest {
					continue
				}
				if name, _ := playerIdentifier(property); name != "split" {
					continue
				}
				if text, ok := playerString(object); ok {
					if delimiter, ok := playerString(value.Args.List[0].Value); ok {
						pool = strings.Split(text, delimiter)
					}
				}
			}
			if pool == nil {
				continue
			}
			set, alr, yes := slices.Index(pool, "set"), slices.Index(pool, "alr"), slices.Index(pool, "yes")
			if set != -1 && alr != -1 && yes != -1 {
				return &playerPool{float64(set), float64(set ^ alr), float64(alr ^ yes)}
			}
		}
	}
	return nil
}

// playerExpressions lists the initializers of a statement that may hold the pool.
func playerExpressions(statement js.IStmt) []js.IExpr {
	switch value := statement.(type) {
	case *js.VarDecl:
		expressions := make([]js.IExpr, 0, len(value.List))
		for _, binding := range value.List {
			if binding.Default != nil {
				expressions = append(expressions, binding.Default)
			}
		}
		return expressions
	case *js.ExprStmt:
		if assignment, ok := ungroupPlayer(value.Value).(*js.BinaryExpr); ok && playerAssignment(assignment.Op) {
			return []js.IExpr{assignment.Y}
		}
	}
	return nil
}

// playerExtract mirrors extract(): the first solver a top-level statement defines.
func playerExtract(node js.IStmt, pool *playerPool, all []js.IStmt) *playerSolver {
	for _, function := range playerFunctions(node) {
		if playerCallsAlrYes(function.body) {
			return playerCreateSolver(function.name, nil, "")
		}
		if pool != nil {
			if solution := playerMatchPoolSolver(function.name, function.body, pool, all); solution != nil {
				return solution
			}
		}
	}
	return nil
}

// playerFunctions lists the functions a top-level statement defines, limited
// to the shapes yt-dlp/ejs looks at (`identifier` in nsig.ts).
func playerFunctions(node js.IStmt) []playerFunction {
	switch statement := node.(type) {
	case *js.FuncDecl:
		if statement.Async || statement.Name == nil {
			return nil
		}
		return []playerFunction{{statement.Name, statement.Body.List}}
	case *js.VarDecl:
		var functions []playerFunction
		for _, binding := range statement.List {
			if function, ok := ungroupPlayer(binding.Default).(*js.FuncDecl); ok && !function.Async {
				if name, ok := binding.Binding.(*js.Var); ok {
					functions = append(functions, playerFunction{name, function.Body.List})
				}
			}
		}
		return functions
	case *js.ExprStmt:
		assignment, ok := ungroupPlayer(statement.Value).(*js.BinaryExpr)
		if !ok || assignment.Op != js.EqToken {
			return nil
		}
		function, ok := ungroupPlayer(assignment.Y).(*js.FuncDecl)
		if !ok || function.Async {
			return nil
		}
		switch ungroupPlayer(assignment.X).(type) {
		case *js.Var, *js.DotExpr, *js.IndexExpr:
			return []playerFunction{{ungroupPlayer(assignment.X), function.Body.List}}
		}
	}
	return nil
}

// playerCallsAlrYes reports whether a function body sets "alr" to "yes"
// directly (`asdasd` in nsig.ts).
func playerCallsAlrYes(body []js.IStmt) bool {
	for _, statement := range body {
		expression, ok := statement.(*js.ExprStmt)
		if !ok {
			continue
		}
		call, ok := ungroupPlayer(expression.Value).(*js.CallExpr)
		if !ok || call.Optional || len(call.Args.List) != 2 || call.Args.List[0].Rest || call.Args.List[1].Rest {
			continue
		}
		object, _, optional, ok := playerMember(call.X)
		if !ok || optional {
			continue
		}
		if _, ok := ungroupPlayer(object).(*js.Var); !ok {
			continue
		}
		first, okFirst := playerString(call.Args.List[0].Value)
		second, okSecond := playerString(call.Args.List[1].Value)
		if !okFirst || !okSecond || first != "alr" || second != "yes" {
			continue
		}
		return true
	}
	return false
}

// playerPosition reads the offset of a pool index (getPosition in nsig.ts): a
// number, a computed property or a number XOR something.
func playerPosition(argument js.Arg) (value float64, isXor, ok bool) {
	if argument.Rest {
		return 0, false, false
	}
	if number, ok := playerNumber(argument.Value); ok {
		return number, false, true
	}
	switch node := ungroupPlayer(argument.Value).(type) {
	case *js.IndexExpr:
		return playerPosition(js.Arg{Value: node.Y})
	case *js.BinaryExpr:
		if node.Op != js.BitXorToken {
			return 0, false, false
		}
		if number, ok := playerNumber(node.Y); ok {
			return number, true, true
		}
		if number, ok := playerNumber(node.X); ok {
			return number, true, true
		}
	}
	return 0, false, false
}

// playerHasNewWithTrue reports whether the statements construct an object with
// `true` as the second argument (hasNewWithTrue in nsig.ts).
func playerHasNewWithTrue(body []js.IStmt) bool {
	found := false
	walkPlayer(body, func(node js.INode) bool {
		create, ok := node.(*js.NewExpr)
		if !ok || create.Args == nil || len(create.Args.List) < 2 {
			return true
		}
		if second := create.Args.List[1]; !second.Rest {
			if literal, ok := playerLiteral(second.Value); ok {
				found = literal.TokenType == js.TrueToken
			} else if negation, ok := ungroupPlayer(second.Value).(*js.UnaryExpr); ok && negation.Op == js.NotToken {
				if number, ok := playerNumber(negation.X); ok {
					found = number == 0
				}
			}
		}
		return !found
	})
	return found
}

// playerFindXorValue finds the hidden call and the offset it adds to the pool
// index of "set" (findXorValue in nsig.ts). The offset is 0 when the indexes
// need no XOR (direct).
func playerFindXorValue(body []js.IStmt, pool *playerPool) (key float64, direct, ok bool) {
	walkPlayer(body, func(node js.INode) bool {
		call, isCall := node.(*js.CallExpr)
		if !isCall || len(call.Args.List) < 2 {
			return true
		}
		_, property, _, member := playerMember(call.X)
		first, xorFirst, okFirst := playerPosition(js.Arg{Value: property})
		second, xorSecond, okSecond := playerPosition(call.Args.List[0])
		third, xorThird, okThird := playerPosition(call.Args.List[1])
		if !member || !okFirst || !okSecond || !okThird {
			return true
		}
		if float64(playerInt32(first)^playerInt32(second)) != pool[1] || float64(playerInt32(second)^playerInt32(third)) != pool[2] {
			return true
		}
		if !xorFirst && !xorSecond && !xorThird {
			key, direct = 0, true
		} else {
			key = float64(playerInt32(first) ^ playerInt32(pool[0]))
		}
		ok = true
		return false
	})
	return key, direct, ok
}

// playerGetCalleeName names what a call invokes (getCalleeName in nsig.ts): an
// identifier, the property of a member expression or the end of a sequence.
func playerGetCalleeName(callee js.IExpr) (string, bool) {
	switch value := ungroupPlayer(callee).(type) {
	case *js.CommaExpr:
		return playerGetCalleeName(value.List[len(value.List)-1])
	case *js.DotExpr, *js.IndexExpr:
		_, property, _, _ := playerMember(value)
		return playerIdentifier(property)
	}
	return playerIdentifier(callee)
}

// playerFindArgs looks for a call of name whose number arguments make key
// (findArgs in nsig.ts), so the solver can pass the indexes it needs.
func playerFindArgs(all []js.IStmt, name string, key float64) ([]float64, bool) {
	var args []float64
	walkPlayer(all, func(node js.INode) bool {
		call, isCall := node.(*js.CallExpr)
		if !isCall || len(call.Args.List) == 0 {
			return true
		}
		if callee, ok := playerGetCalleeName(call.X); !ok || callee != name {
			return true
		}
		first, okFirst := playerArgumentNumber(call.Args.List[0])
		if !okFirst {
			return true
		}
		if len(call.Args.List) > 1 {
			if second, okSecond := playerArgumentNumber(call.Args.List[1]); okSecond && (float64(playerInt32(first)^playerInt32(second)) == key || first+second == key || first-second == key) {
				args = []float64{first, second}
				return false
			}
		}
		if first == key {
			args = []float64{first}
			return false
		}
		return true
	})
	return args, args != nil
}

// playerResolveOp turns the first statement that computes a pool index into
// the assignment that selects "set" (resolveOp in nsig.ts).
func playerResolveOp(statement js.IStmt, key float64) (string, bool) {
	var init js.IExpr
	switch value := statement.(type) {
	case *js.VarDecl:
		for _, binding := range value.List {
			if binding.Default != nil {
				init = binding.Default
				break
			}
		}
	case *js.ExprStmt:
		if assignment, ok := ungroupPlayer(value.Value).(*js.BinaryExpr); ok && playerAssignment(assignment.Op) {
			init = assignment.Y
		}
	}
	slot := ungroupPlayer(init)
	operation, isOperation := slot.(*js.BinaryExpr)
	if !isOperation {
		return playerAssignmentText(slot, key)
	}
	left, right := ungroupPlayer(operation.X), ungroupPlayer(operation.Y)
	slot, literal := right, left
	if playerIsMember(left) {
		slot, literal = left, right
	}
	val, ok := playerNumber(literal)
	if !ok {
		return "", false
	}
	switch operation.Op {
	case js.ModToken:
		if val > key {
			val = key
		} else {
			val = key + val
		}
	case js.BitXorToken:
		val = float64(playerInt32(key) ^ playerInt32(val))
	case js.AddToken:
		val = key - val
	case js.SubToken:
		if slot == left {
			val = key + val
		} else {
			val = val - key
		}
	case js.BitAndToken, js.BitOrToken:
		val = key
	default:
		return "", false
	}
	return playerAssignmentText(slot, val)
}

// playerMatchPoolSolver recognizes the URL builder of a `_tcl` player
// (matchPoolSolver in nsig.ts).
func playerMatchPoolSolver(name js.IExpr, body []js.IStmt, pool *playerPool, all []js.IStmt) *playerSolver {
	if !playerHasNewWithTrue(body) {
		return nil
	}
	key, direct, ok := playerFindXorValue(body, pool)
	if !ok {
		return nil
	}
	if direct {
		return playerCreateSolver(name, nil, "")
	}
	if all != nil {
		if callee, ok := playerSolverName(name); ok {
			if args, ok := playerFindArgs(all, callee, key); ok {
				return playerCreateSolver(name, args, "")
			}
		}
	}
	for _, statement := range body[:min(len(body), 5)] {
		if code, ok := playerResolveOp(statement, key); ok {
			return playerCreateSolver(name, nil, code)
		}
	}
	return nil
}

// playerCreateSolver keeps what the solver needs before the call
// (createSolver in nsig.ts).
func playerCreateSolver(name js.IExpr, args []float64, code string) *playerSolver {
	return &playerSolver{callee: name, args: args, code: code}
}

// playerSolverName names the URL builder: `name` or `object.name`.
func playerSolverName(name js.IExpr) (string, bool) {
	if _, property, _, member := playerMember(name); member {
		return playerIdentifier(property)
	}
	return playerIdentifier(name)
}

// playerArgumentNumber reads a number literal argument.
func playerArgumentNumber(argument js.Arg) (float64, bool) {
	if argument.Rest {
		return 0, false
	}
	return playerNumber(argument.Value)
}

// playerAssignmentText prints `slot = value` for a member expression.
func playerAssignmentText(slot js.IExpr, value float64) (string, bool) {
	if !playerIsMember(slot) {
		return "", false
	}
	var text strings.Builder
	slot.JS(&text)
	return text.String() + " = " + playerNumberText(value), true
}
