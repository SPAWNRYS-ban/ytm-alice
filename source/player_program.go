package main

import (
	"errors"
	"strconv"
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

// playerSolver describes one extracted signature transform: the function that
// builds the player's URL-like object, optional leading arguments found at its
// real call site, and an optional statement that has to run before the call.
type playerSolver struct {
	name   string
	args   []string
	prefix string
}

type playerPosition struct {
	val   int
	isXor bool
}

type playerVisitor struct {
	stopped bool
	fn      func(js.INode)
}

func (v *playerVisitor) Enter(node js.INode) js.IVisitor {
	if v.stopped {
		return nil
	}
	v.fn(node)
	return v
}

func (v *playerVisitor) Exit(js.INode) {}

func playerText(node js.INode) string {
	var text strings.Builder
	node.JS(&text)
	return text.String()
}

func playerNumeric(value js.IExpr) (int, bool) {
	literal, ok := ungroupPlayer(value).(*js.LiteralExpr)
	if !ok || (literal.TokenType != js.IntegerToken && literal.TokenType != js.DecimalToken) {
		return 0, false
	}
	if number, err := strconv.ParseInt(string(literal.Data), 0, 64); err == nil {
		return int(number), true
	}
	if number, err := strconv.ParseFloat(string(literal.Data), 64); err == nil {
		return int(number), true
	}
	return 0, false
}

// playerString decodes the common JavaScript string literal forms. Only the
// pool markers and the split delimiter depend on the value, so a conservative
// decoder is enough.
func playerString(value js.IExpr) (string, bool) {
	literal, ok := ungroupPlayer(value).(*js.LiteralExpr)
	if !ok || literal.TokenType != js.StringToken {
		return "", false
	}
	raw := string(literal.Data)
	if len(raw) < 2 {
		return "", false
	}
	quote := raw[0]
	if (quote != '"' && quote != '\'') || raw[len(raw)-1] != quote {
		return "", false
	}
	body := raw[1 : len(raw)-1]
	if quote == '"' {
		if decoded, err := strconv.Unquote(`"` + body + `"`); err == nil {
			return decoded, true
		}
		return body, true
	}
	body = strings.ReplaceAll(body, `\'`, `'`)
	body = strings.ReplaceAll(body, `"`, `\"`)
	if decoded, err := strconv.Unquote(`"` + body + `"`); err == nil {
		return decoded, true
	}
	return strings.ReplaceAll(raw[1:len(raw)-1], `\'`, `'`), true
}

func playerMember(value js.IExpr) (js.IExpr, bool) {
	switch member := ungroupPlayer(value).(type) {
	case *js.DotExpr:
		if member.Optional {
			return nil, false
		}
		return member.Y, true
	case *js.IndexExpr:
		if member.Optional {
			return nil, false
		}
		return member.Y, true
	}
	return nil, false
}

func playerIsMember(value js.IExpr) bool {
	switch ungroupPlayer(value).(type) {
	case *js.DotExpr, *js.IndexExpr:
		return true
	}
	return false
}

// playerExpressions mirrors getExpressions from ejs 0.9.0.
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

// extractPlayerPool finds the player's string table and the XOR offsets that
// identify the "set"/"alr"/"yes" markers inside it.
func extractPlayerPool(statements []js.IStmt) (*[3]int, bool) {
	limit := len(statements)
	if limit > 30 {
		limit = 30
	}
	for _, statement := range statements[:limit] {
		for _, expression := range playerExpressions(statement) {
			var pool []string
			switch value := ungroupPlayer(expression).(type) {
			case *js.ArrayExpr:
				if len(value.List) <= 500 {
					continue
				}
				pool = make([]string, len(value.List))
				for i, element := range value.List {
					if element.Value != nil {
						if text, ok := playerString(element.Value); ok {
							pool[i] = text
						}
					}
				}
			case *js.CallExpr:
				if value.Optional {
					continue
				}
				member, ok := ungroupPlayer(value.X).(*js.DotExpr)
				if !ok || member.Optional {
					continue
				}
				// The property is a "split" identifier for a normal dot member,
				// but minified players can encode it as a quoted string literal.
				propName := strings.Trim(playerText(member.Y), `"'`)
				if propName != "split" || len(value.Args.List) != 1 {
					continue
				}
				source, sourceOK := playerString(member.X)
				delimiter, delimiterOK := playerString(value.Args.List[0].Value)
				if !sourceOK || !delimiterOK {
					continue
				}
				pool = strings.Split(source, delimiter)
			}
			if pool == nil {
				continue
			}
			set, alr, yes := -1, -1, -1
			for i, item := range pool {
				switch item {
				case "set":
					if set == -1 {
						set = i
					}
				case "alr":
					if alr == -1 {
						alr = i
					}
				case "yes":
					if yes == -1 {
						yes = i
					}
				}
			}
			if set != -1 && alr != -1 && yes != -1 {
				return &[3]int{set, set ^ alr, alr ^ yes}, true
			}
		}
	}
	return nil, false
}

// playerHasAlrCall recognizes the pre-obfuscation solver shape where
// object.set("alr", "yes") is a direct statement of the function body.
func playerHasAlrCall(statements []js.IStmt) bool {
	for _, statement := range statements {
		expression, ok := statement.(*js.ExprStmt)
		if !ok {
			continue
		}
		call, ok := ungroupPlayer(expression.Value).(*js.CallExpr)
		if !ok || call.Optional || len(call.Args.List) != 2 {
			continue
		}
		property, ok := playerMember(call.X)
		if !ok {
			continue
		}
		// The property is a simple identifier when parsed as a dot member; the
		// tokenizer may hand it back either as a Var or as a quoted literal.
		if strings.Trim(playerText(property), `"'`) == "" {
			continue
		}
		first, firstOK := playerString(call.Args.List[0].Value)
		second, secondOK := playerString(call.Args.List[1].Value)
		if firstOK && secondOK && first == "alr" && second == "yes" {
			return true
		}
	}
	return false
}

func playerPositionOf(value js.IExpr) (playerPosition, bool) {
	switch node := ungroupPlayer(value).(type) {
	case *js.LiteralExpr:
		if number, ok := playerNumeric(node); ok {
			return playerPosition{val: number}, true
		}
	case *js.IndexExpr:
		if !node.Optional {
			return playerPositionOf(node.Y)
		}
	case *js.BinaryExpr:
		if node.Op == js.BitXorToken {
			if number, ok := playerNumeric(node.Y); ok {
				return playerPosition{val: number, isXor: true}, true
			}
			if number, ok := playerNumeric(node.X); ok {
				return playerPosition{val: number, isXor: true}, true
			}
		}
	}
	return playerPosition{}, false
}

func playerHasNewWithTrue(statements []js.IStmt) bool {
	found := false
	var visitor *playerVisitor
	visitor = &playerVisitor{fn: func(node js.INode) {
		construct, ok := node.(*js.NewExpr)
		if !ok || construct.Args == nil || len(construct.Args.List) < 2 {
			return
		}
		second := construct.Args.List[1].Value
		if literal, ok := ungroupPlayer(second).(*js.LiteralExpr); ok && literal.TokenType == js.TrueToken {
			found = true
			visitor.stopped = true
			return
		}
		if unary, ok := ungroupPlayer(second).(*js.UnaryExpr); ok && unary.Op == js.NotToken {
			if number, ok := playerNumeric(unary.X); ok && number == 0 {
				found = true
				visitor.stopped = true
			}
		}
	}}
	js.Walk(visitor, &js.BlockStmt{List: statements})
	return found
}

func playerFindXorValue(statements []js.IStmt, pool [3]int) (key int, direct bool, ok bool) {
	var visitor *playerVisitor
	visitor = &playerVisitor{fn: func(node js.INode) {
		call, callOK := node.(*js.CallExpr)
		if !callOK || len(call.Args.List) < 2 {
			return
		}
		property, memberOK := playerMember(call.X)
		if !memberOK {
			return
		}
		first, firstOK := playerPositionOf(property)
		second, secondOK := playerPositionOf(call.Args.List[0].Value)
		third, thirdOK := playerPositionOf(call.Args.List[1].Value)
		if !firstOK || !secondOK || !thirdOK {
			return
		}
		if (first.val^second.val) != pool[1] || (second.val^third.val) != pool[2] {
			return
		}
		if !first.isXor && !second.isXor && !third.isXor {
			direct, ok = true, true
		} else {
			key, ok = first.val^pool[0], true
		}
		visitor.stopped = true
	}}
	js.Walk(visitor, &js.BlockStmt{List: statements})
	return key, direct, ok
}

func playerCalleeName(value js.IExpr) string {
	switch node := ungroupPlayer(value).(type) {
	case *js.Var:
		return string(node.Name())
	case *js.DotExpr:
		if name, ok := ungroupPlayer(node.Y).(*js.Var); ok {
			return string(name.Name())
		}
	case *js.IndexExpr:
		if name, ok := ungroupPlayer(node.Y).(*js.Var); ok {
			return string(name.Name())
		}
	case *js.CommaExpr:
		if len(node.List) != 0 {
			return playerCalleeName(node.List[len(node.List)-1])
		}
	}
	return ""
}

func playerFindArgs(statements []js.IStmt, name string, key int) ([]string, bool) {
	if name == "" {
		return nil, false
	}
	var result []string
	var visitor *playerVisitor
	visitor = &playerVisitor{fn: func(node js.INode) {
		call, ok := node.(*js.CallExpr)
		if !ok || playerCalleeName(call.X) != name || len(call.Args.List) == 0 {
			return
		}
		first, firstOK := playerNumeric(call.Args.List[0].Value)
		second, secondOK := 0, false
		if len(call.Args.List) > 1 {
			second, secondOK = playerNumeric(call.Args.List[1].Value)
		}
		if firstOK && secondOK && (first^second == key || first+second == key || first-second == key) {
			result = []string{strconv.Itoa(first), strconv.Itoa(second)}
			visitor.stopped = true
			return
		}
		if firstOK && first == key {
			result = []string{strconv.Itoa(first)}
			visitor.stopped = true
		}
	}}
	for _, statement := range statements {
		js.Walk(visitor, statement)
		if visitor.stopped {
			break
		}
	}
	return result, result != nil
}

func playerResolveOp(statement js.IStmt, key int) (string, bool) {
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
	if init == nil {
		return "", false
	}
	init = ungroupPlayer(init)
	if playerIsMember(init) {
		return playerText(init) + " = " + strconv.Itoa(key), true
	}
	binary, ok := init.(*js.BinaryExpr)
	if !ok {
		return "", false
	}
	leftMember := playerIsMember(binary.X)
	slot, literal := binary.Y, binary.X
	if leftMember {
		slot, literal = binary.X, binary.Y
	}
	if !playerIsMember(slot) {
		return "", false
	}
	value, ok := playerNumeric(literal)
	if !ok {
		return "", false
	}
	var resolved int
	switch binary.Op {
	case js.ModToken:
		if value > key {
			resolved = key
		} else {
			resolved = key + value
		}
	case js.BitXorToken:
		resolved = key ^ value
	case js.AddToken:
		resolved = key - value
	case js.SubToken:
		if leftMember {
			resolved = key + value
		} else {
			resolved = value - key
		}
	case js.BitAndToken, js.BitOrToken:
		resolved = key
	default:
		return "", false
	}
	return playerText(slot) + " = " + strconv.Itoa(resolved), true
}

func playerMatchPoolSolver(name js.IExpr, statements []js.IStmt, pool [3]int, all []js.IStmt) (playerSolver, bool) {
	if !playerHasNewWithTrue(statements) {
		return playerSolver{}, false
	}
	key, direct, ok := playerFindXorValue(statements, pool)
	if !ok {
		return playerSolver{}, false
	}
	if direct {
		return playerSolver{name: playerText(name)}, true
	}
	if args, ok := playerFindArgs(all, playerCalleeName(name), key); ok {
		return playerSolver{name: playerText(name), args: args}, true
	}
	limit := len(statements)
	if limit > 5 {
		limit = 5
	}
	for _, statement := range statements[:limit] {
		if code, ok := playerResolveOp(statement, key); ok {
			return playerSolver{name: playerText(name), prefix: code}, true
		}
	}
	return playerSolver{}, false
}

// playerExtract mirrors extract() from ejs 0.9.0 for one statement.
func playerExtract(statement js.IStmt, pool *[3]int, all []js.IStmt) (playerSolver, bool) {
	type option struct {
		name       js.IExpr
		statements []js.IStmt
	}
	options := []option{}
	switch value := statement.(type) {
	case *js.FuncDecl:
		if !value.Async && value.Name != nil {
			options = append(options, option{name: value.Name, statements: value.Body.List})
		}
	case *js.ExprStmt:
		assignment, ok := ungroupPlayer(value.Value).(*js.BinaryExpr)
		if !ok || assignment.Op != js.EqToken {
			return playerSolver{}, false
		}
		function, ok := ungroupPlayer(assignment.Y).(*js.FuncDecl)
		if !ok || function.Async {
			return playerSolver{}, false
		}
		switch ungroupPlayer(assignment.X).(type) {
		case *js.Var, *js.DotExpr, *js.IndexExpr, *js.CallExpr:
			options = append(options, option{name: assignment.X, statements: function.Body.List})
		}
	case *js.VarDecl:
		for _, binding := range value.List {
			name, ok := binding.Binding.(*js.Var)
			if !ok || binding.Default == nil {
				continue
			}
			function, ok := ungroupPlayer(binding.Default).(*js.FuncDecl)
			if !ok || function.Async {
				continue
			}
			options = append(options, option{name: name, statements: function.Body.List})
		}
	}
	for _, item := range options {
		if playerHasAlrCall(item.statements) {
			return playerSolver{name: playerText(item.name)}, true
		}
		if pool != nil {
			if solver, ok := playerMatchPoolSolver(item.name, item.statements, *pool, all); ok {
				return solver, true
			}
		}
	}
	return playerSolver{}, false
}

// Mirror the yt-dlp/ejs 0.9.0 preprocessing with a native parser. Meriyah's
// JavaScript AST takes over 25s on a Station Micro. This only parses text;
// all execution stays in the memory- and time-bounded isolated helper.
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
	kept := make([]js.IStmt, 0, len(body.List))
	for _, statement := range body.List[skip:] {
		switch value := statement.(type) {
		case *js.ExprStmt:
			switch expression := ungroupPlayer(value.Value).(type) {
			case *js.BinaryExpr:
				if !playerAssignment(expression.Op) {
					continue
				}
			case *js.LiteralExpr:
			default:
				continue // Do not execute the native player's startup calls.
			}
		}
		kept = append(kept, statement)
	}
	pool, hasPool := extractPlayerPool(kept)
	var poolValue *[3]int
	if hasPool {
		poolValue = pool
	}
	solvers := []playerSolver{}
	for _, statement := range kept {
		if solver, ok := playerExtract(statement, poolValue, kept); ok {
			solvers = append(solvers, solver)
		}
	}
	if len(solvers) == 0 {
		return "", invalid
	}
	body.List = kept
	var code strings.Builder
	for _, kind := range []string{"sig", "n"} {
		code.WriteString("_result." + kind + " = (_input) => {const results=new Set();for(const generate of [")
		for _, solver := range solvers {
			code.WriteString("()=>{")
			if solver.prefix != "" {
				code.WriteString(solver.prefix + ";")
			}
			code.WriteString("const url=(" + solver.name + ")(")
			for _, arg := range solver.args {
				code.WriteString(arg + ",")
			}
			code.WriteString(`"https://youtube.com/watch?v=yt-dlp-wins","s",`)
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

// Browser globals supplied by the upstream EJS preprocessing stage.
const playerPrelude = `
if(typeof globalThis.XMLHttpRequest==='undefined'){globalThis.XMLHttpRequest={prototype:{}};}
if(typeof URL==='undefined'){globalThis.location={hash:'',host:'www.youtube.com',hostname:'www.youtube.com',href:'https://www.youtube.com/watch?v=yt-dlp-wins',origin:'https://www.youtube.com',password:'',pathname:'/watch',port:'',protocol:'https:',search:'?v=yt-dlp-wins',username:''};}else{globalThis.location=new URL('https://www.youtube.com/watch?v=yt-dlp-wins');}
if(typeof globalThis.document==='undefined'){globalThis.document=Object.create(null);}
if(typeof globalThis.navigator==='undefined'){globalThis.navigator=Object.create(null);}
if(typeof globalThis.self==='undefined'){globalThis.self=globalThis;}
if(typeof globalThis.window==='undefined'){globalThis.window=globalThis;}
`
