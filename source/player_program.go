package main

import (
	"errors"
	"slices"
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

func ungroupPlayer(value js.IExpr) js.IExpr {
	for {
		group, ok := value.(*js.GroupExpr)
		if !ok {
			return value
		}
		value = group.X
	}
}

func playerAssignment(op js.TokenType) bool {
	switch op {
	case js.EqToken, js.AddEqToken, js.SubEqToken, js.MulEqToken, js.DivEqToken,
		js.ModEqToken, js.ExpEqToken, js.LtLtEqToken, js.GtGtEqToken, js.GtGtGtEqToken,
		js.BitAndEqToken, js.BitOrEqToken, js.BitXorEqToken, js.AndEqToken, js.OrEqToken, js.NullishEqToken:
		return true
	}
	return false
}

// playerCallTarget describes what a call invokes: an identifier or a chain of them.
type playerCallTarget struct {
	name     string
	member   bool
	object   *playerCallTarget
	property *playerCallTarget
}

// Mirror the yt-dlp/ejs 0.9.0 preprocessing (src/yt/solver/solvers.ts and setup.ts,
// commits 40b7a7d and 1c493d6) with a native parser. Meriyah's JavaScript AST takes
// over 25s on a Station Micro. This only parses text; all execution stays in the
// memory- and time-bounded isolated helper.
func preprocessPlayer(source string) (string, error) {
	invalid := errors.New("YouTube изменил структуру декодера аудиопотока")
	if len(source) > 4<<20 {
		return "", invalid
	}
	program, err := js.Parse(parse.NewInputString(source), js.Options{})
	if err != nil {
		return "", invalid
	}
	var body *js.BlockStmt
	skip := 0
	if len(program.List) == 1 || len(program.List) == 2 {
		if expression, ok := program.List[len(program.List)-1].(*js.ExprStmt); ok {
			if call, ok := ungroupPlayer(expression.Value).(*js.CallExpr); ok {
				target := ungroupPlayer(call.X)
				if len(program.List) == 1 {
					switch member := target.(type) {
					case *js.DotExpr:
						target = ungroupPlayer(member.X)
					case *js.IndexExpr:
						target = ungroupPlayer(member.X)
					default:
						target = nil
					}
				} else {
					skip = 1
				}
				if function, ok := target.(*js.FuncDecl); ok {
					body = &function.Body
				}
			}
		}
	}
	if body == nil || len(body.List) < skip {
		return "", invalid
	}
	helpers := playerFindPrototypeHelpers(body.List[skip:])
	kept := make([]js.IStmt, 0, len(body.List))
	for _, statement := range body.List[skip:] {
		if expression, ok := statement.(*js.ExprStmt); ok {
			switch value := ungroupPlayer(expression.Value).(type) {
			case *js.CallExpr:
				if !playerCallsHelper(value, helpers) {
					continue // Only the prototype helpers of the player may run.
				}
			case *js.BinaryExpr:
				if !playerAssignment(value.Op) {
					continue
				}
			case *js.LiteralExpr:
			default:
				continue // Do not execute the native player's startup calls.
			}
		}
		kept = append(kept, statement)
	}
	solutions := playerGetSolutions(kept)
	if len(solutions) == 0 {
		return "", invalid
	}
	body.List = kept
	var code strings.Builder
	for _, kind := range []string{"sig", "n"} {
		code.WriteString("_result." + kind + " = (_input) => {const results=new Set();for(const generate of [")
		for _, solution := range solutions {
			var callee strings.Builder
			ungroupPlayer(solution.callee).JS(&callee)
			code.WriteString("()=>{" + solution.code)
			if solution.code != "" {
				code.WriteString(";")
			}
			code.WriteString("const url=(" + callee.String() + ")(")
			for _, argument := range solution.args {
				code.WriteString(playerNumberText(argument) + ",")
			}
			code.WriteString("'https://youtube.com/watch?v=yt-dlp-wins','s',")
			if kind == "sig" {
				code.WriteString("encodeURIComponent(_input)")
			} else {
				code.WriteString("undefined")
			}
			code.WriteString(");url.set('n',")
			if kind == "n" {
				code.WriteString("_input")
			} else {
				code.WriteString("undefined")
			}
			code.WriteString(");const proto=Object.getPrototypeOf(url);for(const key of Object.keys(proto).concat(Object.getOwnPropertyNames(proto))){if(!['constructor','set','get','clone'].includes(key)){url[key]();break;}}")
			if kind == "sig" {
				code.WriteString("const s=url.get('s');return s?decodeURIComponent(s):null;")
			} else {
				code.WriteString("return url.get('n')??null;")
			}
			code.WriteString("},")
		}
		code.WriteString("]){try{results.add(generate());}catch(e){}}if(results.size!==1){throw new Error('player transform failed');}return results.values().next().value;};\n")
	}
	generated, err := js.Parse(parse.NewInputString(code.String()), js.Options{})
	if err != nil {
		return "", invalid
	}
	body.List = append(body.List, generated.List...)
	var output strings.Builder
	output.WriteString(playerPrelude)
	program.JS(&output)
	return output.String(), nil
}

// playerGetSolutions lists the functions that build the player's URL object
// (getSolutions in solvers.ts).
func playerGetSolutions(statements []js.IStmt) []playerSolver {
	pool := playerExtractArray(statements)
	var solutions []playerSolver
	for _, statement := range statements {
		if solution := playerExtract(statement, pool, statements); solution != nil {
			solutions = append(solutions, *solution)
		}
	}
	return solutions
}

// playerCallsHelper reports whether a statement-level call is kept: only the
// calls of the prototype helpers run, in a plain (not optional) chain.
func playerCallsHelper(call *js.CallExpr, helpers []playerCallTarget) bool {
	_, _, optional, _ := playerMember(call.X)
	if call.Optional || optional {
		return false
	}
	return slices.ContainsFunc(helpers, func(helper playerCallTarget) bool {
		return helper.matches(call.X)
	})
}

// playerFindPrototypeHelpers lists the functions assigned at the top level that
// write a prototype (findPrototypeHelpers in solvers.ts, commit 40b7a7d). Their
// calls stay in the program because the URL builder may need what they install.
func playerFindPrototypeHelpers(body []js.IStmt) []playerCallTarget {
	var helpers []playerCallTarget
	for _, statement := range body {
		expression, ok := statement.(*js.ExprStmt)
		if !ok {
			continue
		}
		assignment, ok := ungroupPlayer(expression.Value).(*js.BinaryExpr)
		if !ok {
			continue
		}
		function, ok := ungroupPlayer(assignment.Y).(*js.FuncDecl)
		if !ok {
			continue
		}
		for _, line := range function.Body.List {
			setter, ok := line.(*js.ExprStmt)
			if !ok {
				continue
			}
			write, ok := ungroupPlayer(setter.Value).(*js.BinaryExpr)
			if !ok {
				continue
			}
			_, property, _, member := playerMember(write.X)
			if name, _ := playerIdentifier(property); !member || name != "prototype" {
				continue
			}
			if helper, ok := playerCallTargetOf(ungroupPlayer(assignment.X)); ok {
				helpers = append(helpers, helper)
			}
			break
		}
	}
	return helpers
}

// playerCallTargetOf describes an identifier or a chain of them
// (makePrototypeHelpersIdentifier in solvers.ts).
func playerCallTargetOf(expr js.IExpr) (playerCallTarget, bool) {
	if object, property, _, member := playerMember(expr); member {
		owner, ok := playerCallTargetOf(object)
		if !ok {
			return playerCallTarget{}, false
		}
		key, ok := playerCallTargetOf(property)
		if !ok {
			return playerCallTarget{}, false
		}
		return playerCallTarget{member: true, object: &owner, property: &key}, true
	}
	name, ok := playerIdentifier(expr)
	return playerCallTarget{name: name}, ok
}

// matches reports whether a call target has this shape (matchesStructure in utils.ts).
func (helper *playerCallTarget) matches(callee js.IExpr) bool {
	if object, property, _, member := playerMember(callee); member {
		return helper.member && helper.object.matches(object) && helper.property.matches(property)
	}
	name, ok := playerIdentifier(callee)
	return ok && !helper.member && name == helper.name
}

// Browser globals supplied by the upstream EJS preprocessing stage.
const playerPrelude = `
if(typeof globalThis.XMLHttpRequest==='undefined'){globalThis.XMLHttpRequest={prototype:{}};}
if(typeof URL==='undefined'){globalThis.location={hash:'',host:'www.youtube.com',hostname:'www.youtube.com',href:'https://www.youtube.com/watch?v=yt-dlp-wins',origin:'https://www.youtube.com',password:'',pathname:'/watch',port:'',protocol:'https:',search:'?v=yt-dlp-wins',username:''};}else{globalThis.location=new URL('https://www.youtube.com/watch?v=yt-dlp-wins');}
if(typeof globalThis.document==='undefined'){globalThis.document=Object.create(null);}
if(typeof globalThis.navigator==='undefined'){globalThis.navigator=Object.create(null);}
if(typeof globalThis.self==='undefined'){globalThis.self=globalThis;}
if(typeof globalThis.window==='undefined'){globalThis.window=globalThis;}
globalThis.window.location=globalThis.location;
`
