package main

import (
	"bytes"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2/js"
)

// Reading the AST the way yt-dlp/ejs reads meriyah's: src/utils.ts (matchesStructure)
// and the walk of Object.values in src/yt/solver/nsig.ts of version 0.9.0
// (commit 1c493d6), both Unlicense.

// playerMember splits a member expression; ok is false for anything else.
// Parentheses are skipped because meriyah has no node for them.
func playerMember(expr js.IExpr) (object, property js.IExpr, optional, ok bool) {
	switch value := ungroupPlayer(expr).(type) {
	case *js.DotExpr:
		return value.X, value.Y, value.Optional, true
	case *js.IndexExpr:
		return value.X, value.Y, value.Optional, true
	}
	return nil, nil, false, false
}

// playerIsMember reports whether the expression is a member expression.
func playerIsMember(expr js.IExpr) bool {
	_, _, _, ok := playerMember(expr)
	return ok
}

// playerIdentifier reads an identifier, including the property of `a.b`.
func playerIdentifier(expr js.IExpr) (string, bool) {
	if value, ok := ungroupPlayer(expr).(*js.Var); ok {
		return string(value.Name()), true
	}
	if literal, ok := playerLiteral(expr); ok && literal.TokenType == js.IdentifierToken {
		return string(literal.Data), true
	}
	return "", false
}

// playerLiteral reads a literal. The parser stores some literals by value,
// such as the property of `a.b`, and others by pointer.
func playerLiteral(expr js.IExpr) (js.LiteralExpr, bool) {
	switch value := ungroupPlayer(expr).(type) {
	case js.LiteralExpr:
		return value, true
	case *js.LiteralExpr:
		return *value, true
	}
	return js.LiteralExpr{}, false
}

// walkPlayer visits each statement and everything below it, depth first and in
// source order. This is the order yt-dlp/ejs gets from Object.values over
// meriyah's nodes, and the first-match searches in the solver depend on it.
// It returns false when visit has stopped the walk.
func walkPlayer(statements []js.IStmt, visit func(js.INode) bool) bool {
	walker := playerWalker{visit}
	for _, statement := range statements {
		if !walker.stmt(statement) {
			return false
		}
	}
	return true
}

type playerWalker struct {
	visit func(js.INode) bool
}

func (w playerWalker) stmts(list []js.IStmt) bool {
	for _, statement := range list {
		if !w.stmt(statement) {
			return false
		}
	}
	return true
}

func (w playerWalker) stmt(statement js.IStmt) bool {
	return statement == nil || w.walk(statement)
}

func (w playerWalker) expr(expression js.IExpr) bool {
	return expression == nil || w.walk(expression)
}

func (w playerWalker) binding(value js.IBinding) bool {
	return value == nil || w.walk(value)
}

func (w playerWalker) arguments(list []js.Arg) bool {
	for _, argument := range list {
		if !w.expr(argument.Value) {
			return false
		}
	}
	return true
}

func (w playerWalker) element(element js.BindingElement) bool {
	return w.binding(element.Binding) && w.expr(element.Default)
}

func (w playerWalker) params(params *js.Params) bool {
	for _, element := range params.List {
		if !w.element(element) {
			return false
		}
	}
	return w.binding(params.Rest)
}

func (w playerWalker) key(name *js.PropertyName) bool {
	if name == nil {
		return true
	}
	if name.Computed != nil {
		return w.expr(name.Computed)
	}
	if name.Literal.TokenType != js.ErrorToken {
		return w.walk(&name.Literal)
	}
	return true
}

func (w playerWalker) classKey(name *js.ClassElementName) bool {
	if name.Private != nil {
		return w.walk(name.Private)
	}
	return w.key(&name.PropertyName)
}

// walk visits node and then its children in the order of meriyah's node
// properties, which is the source order except where noted.
func (w playerWalker) walk(node js.INode) bool {
	if node == nil || !w.visit(node) {
		return false
	}
	switch n := node.(type) {
	case *js.GroupExpr:
		return w.expr(n.X)
	case *js.VarDecl: // VariableDeclaration: declarations.
		for _, element := range n.List {
			if !w.element(element) {
				return false
			}
		}
		return true
	case *js.FuncDecl: // FunctionExpression: id, params, body.
		return (n.Name == nil || w.walk(n.Name)) && w.params(&n.Params) && w.stmts(n.Body.List)
	case *js.ArrowFunc: // params, body.
		return w.params(&n.Params) && w.stmts(n.Body.List)
	case *js.MethodDecl: // MethodDefinition: key, value.
		return w.classKey(&n.Name) && w.params(&n.Params) && w.stmts(n.Body.List)
	case *js.ClassDecl: // ClassExpression: id, superClass, body.
		if n.Name != nil && !w.walk(n.Name) || !w.expr(n.Extends) {
			return false
		}
		for i := range n.List {
			member := &n.List[i]
			if member.StaticBlock != nil { // StaticBlock: body.
				if !w.walk(member.StaticBlock) {
					return false
				}
			} else if member.Method != nil {
				if !w.walk(member.Method) {
					return false
				}
			} else if !w.classKey(&member.Field.Name) || !w.expr(member.Field.Init) { // PropertyDefinition: key, value.
				return false
			}
		}
		return true
	case *js.BindingArray: // ArrayPattern: elements, rest.
		for _, element := range n.List {
			if !w.element(element) {
				return false
			}
		}
		return w.binding(n.Rest)
	case *js.BindingObject: // ObjectPattern: properties, rest.
		for _, item := range n.List {
			if !w.key(item.Key) || !w.element(item.Value) {
				return false
			}
		}
		return n.Rest == nil || w.walk(n.Rest)
	case *js.BlockStmt:
		return w.stmts(n.List)
	case *js.ExprStmt:
		return w.expr(n.Value)
	case *js.IfStmt: // test, consequent, alternate.
		return w.expr(n.Cond) && w.stmt(n.Body) && w.stmt(n.Else)
	case *js.DoWhileStmt: // body, test.
		return w.stmt(n.Body) && w.expr(n.Cond)
	case *js.WhileStmt: // test, body.
		return w.expr(n.Cond) && w.stmt(n.Body)
	case *js.ForStmt: // init, test, update, body.
		return w.expr(n.Init) && w.expr(n.Cond) && w.expr(n.Post) && (n.Body == nil || w.walk(n.Body))
	case *js.ForInStmt: // body, left, right.
		return (n.Body == nil || w.walk(n.Body)) && w.expr(n.Init) && w.expr(n.Value)
	case *js.ForOfStmt: // left, right, body.
		return w.expr(n.Init) && w.expr(n.Value) && (n.Body == nil || w.walk(n.Body))
	case *js.CaseClause: // SwitchCase: test, consequent.
		return w.expr(n.Cond) && w.stmts(n.List)
	case *js.SwitchStmt: // discriminant, cases.
		if !w.expr(n.Init) {
			return false
		}
		for i := range n.List {
			if !w.walk(&n.List[i]) {
				return false
			}
		}
		return true
	case *js.ReturnStmt:
		return w.expr(n.Value)
	case *js.WithStmt: // object, body.
		return w.expr(n.Cond) && w.stmt(n.Body)
	case *js.LabelledStmt: // label, body.
		return w.stmt(n.Value)
	case *js.ThrowStmt:
		return w.expr(n.Value)
	case *js.TryStmt: // block, handler (param, body), finalizer.
		return (n.Body == nil || w.walk(n.Body)) && w.binding(n.Binding) && (n.Catch == nil || w.walk(n.Catch)) && (n.Finally == nil || w.walk(n.Finally))
	case *js.ExportStmt:
		return w.expr(n.Decl)
	case *js.ArrayExpr:
		for i := range n.List {
			if !w.expr(n.List[i].Value) {
				return false
			}
		}
		return true
	case *js.ObjectExpr: // Property: key, value.
		for i := range n.List {
			if !w.key(n.List[i].Name) || !w.expr(n.List[i].Value) || !w.expr(n.List[i].Init) {
				return false
			}
		}
		return true
	case *js.TemplateExpr: // TemplateLiteral: expressions; TaggedTemplateExpression: tag, quasi.
		if !w.expr(n.Tag) {
			return false
		}
		for i := range n.List {
			if !w.expr(n.List[i].Expr) {
				return false
			}
		}
		return true
	case *js.DotExpr: // MemberExpression: object, property.
		return w.expr(n.X) && w.expr(n.Y)
	case *js.IndexExpr:
		return w.expr(n.X) && w.expr(n.Y)
	case *js.NewExpr: // callee, arguments.
		return w.expr(n.X) && (n.Args == nil || w.arguments(n.Args.List))
	case *js.CallExpr: // callee, arguments.
		return w.expr(n.X) && w.arguments(n.Args.List)
	case *js.UnaryExpr:
		return w.expr(n.X)
	case *js.BinaryExpr: // AssignmentExpression, BinaryExpression, LogicalExpression: left, right.
		return w.expr(n.X) && w.expr(n.Y)
	case *js.CondExpr: // test, consequent, alternate.
		return w.expr(n.Cond) && w.expr(n.X) && w.expr(n.Y)
	case *js.YieldExpr:
		return w.expr(n.X)
	case *js.CommaExpr:
		for _, item := range n.List {
			if !w.expr(item) {
				return false
			}
		}
		return true
	}
	return true
}

// playerNumber reads a numeric literal, the value meriyah exposes as Literal.value.
func playerNumber(expr js.IExpr) (float64, bool) {
	literal, ok := playerLiteral(expr)
	if !ok {
		return 0, false
	}
	data := literal.Data
	if bytes.ContainsRune(data, '_') {
		data = []byte(strings.ReplaceAll(string(data), "_", ""))
	}
	switch literal.TokenType {
	case js.DecimalToken:
		value, err := strconv.ParseFloat(string(data), 64)
		return value, err == nil
	case js.IntegerToken:
		if strings.HasSuffix(string(data), "n") { // A BigInt literal is not a number.
			return 0, false
		}
		value, err := strconv.ParseFloat(string(data), 64)
		return value, err == nil
	case js.HexadecimalToken:
		return playerRadix(data, 16)
	case js.BinaryToken:
		return playerRadix(data, 2)
	case js.OctalToken:
		return playerRadix(data, 8)
	}
	return 0, false
}

// playerRadix reads a 0x, 0o or 0b integer of any length.
func playerRadix(data []byte, base int) (float64, bool) {
	if len(data) <= 2 {
		return 0, false
	}
	digits, ok := new(big.Int).SetString(string(data[2:]), base)
	if !ok {
		return 0, false
	}
	value, _ := new(big.Float).SetInt(digits).Float64()
	return value, true
}

// playerInt32 converts a number for a bitwise operator as JavaScript does.
func playerInt32(value float64) int32 {
	if value != value || math.IsInf(value, 0) {
		return 0
	}
	value = math.Mod(math.Trunc(value), 1<<32)
	if value < 0 {
		value += 1 << 32
	}
	if value >= 1<<31 {
		value -= 1 << 32
	}
	return int32(value)
}

// playerNumberText formats a number for generated code the way JavaScript does.
func playerNumberText(value float64) string {
	switch {
	case value != value:
		return "NaN"
	case value == 0:
		return "0"
	case value < 0:
		return "-" + playerNumberText(-value)
	case math.IsInf(value, 0):
		return "Infinity"
	case value == math.Trunc(value) && value < 1<<63:
		return strconv.FormatInt(int64(value), 10)
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	position, _ := strconv.Atoi(exponent)
	position++
	switch {
	case len(digits) <= position && position <= 21:
		return digits + strings.Repeat("0", position-len(digits))
	case 0 < position && position <= 21:
		return digits[:position] + "." + digits[position:]
	case -6 < position && position <= 0:
		return "0." + strings.Repeat("0", -position) + digits
	}
	sign := "+"
	if position <= 0 {
		sign = "-"
	}
	position = max(position-1, 1-position)
	if len(digits) == 1 {
		return digits + "e" + sign + strconv.Itoa(position)
	}
	return digits[:1] + "." + digits[1:] + "e" + sign + strconv.Itoa(position)
}

// playerString reads a string literal as the UTF-16 text meriyah exposes as
// Literal.value, one code unit per rune.
func playerString(expr js.IExpr) (string, bool) {
	literal, ok := playerLiteral(expr)
	if !ok || literal.TokenType != js.StringToken || len(literal.Data) < 2 {
		return "", false
	}
	data := literal.Data
	if (data[0] != '\'' && data[0] != '"') || data[len(data)-1] != data[0] {
		return "", false
	}
	data = data[1 : len(data)-1]
	var text strings.Builder
	text.Grow(len(data))
	for i := 0; i < len(data); {
		if data[i] != '\\' || i+1 == len(data) {
			i += playerCharacter(&text, data[i:], false)
			continue
		}
		i++
		if data[i] == '\r' || data[i] == '\n' { // Line continuation.
			if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
				i++
			}
			i++
			continue
		}
		if value, ok := playerSimpleEscape[data[i]]; ok {
			playerUnit(&text, value)
			i++
			continue
		}
		switch {
		case data[i] == 'u' && i+1 < len(data) && data[i+1] == '{':
			if units, size, ok := playerUnicodeEscape(data, i); ok {
				for _, value := range units {
					playerUnit(&text, value)
				}
				i += size
				continue
			}
		case data[i] == 'x' || data[i] == 'u':
			if value, size, ok := playerHexEscape(data, i); ok {
				playerUnit(&text, value)
				i += size
				continue
			}
		case '0' <= data[i] && data[i] <= '7':
			// Legacy octal escape: up to three digits after a 0, 1, 2 or 3, otherwise two.
			value, size := uint16(data[i]-'0'), 1
			limit := 2
			if data[i] <= '3' {
				limit = 3
			}
			for size < limit && i+size < len(data) && '0' <= data[i+size] && data[i+size] <= '7' {
				value = value*8 + uint16(data[i+size]-'0')
				size++
			}
			playerUnit(&text, value)
			i += size
			continue
		}
		// Any other escaped character is itself.
		i += playerCharacter(&text, data[i:], true)
	}
	return text.String(), true
}

// playerUnit writes one UTF-16 code unit. A surrogate is not a valid rune, so it
// moves to plane 3 (U+3D800 to U+3DFFF); other text stays itself.
func playerUnit(text *strings.Builder, value uint16) {
	if value&0xF800 == 0xD800 {
		text.WriteRune(rune(value) | 0x30000)
		return
	}
	text.WriteRune(rune(value))
}

// playerCharacter writes one source character as UTF-16 code units and reports how
// many bytes it took. An invalid byte is kept as is; after a backslash, U+2028 and
// U+2029 continue the line instead.
func playerCharacter(text *strings.Builder, data []byte, escaped bool) int {
	char, size := utf8.DecodeRune(data)
	switch {
	case char == utf8.RuneError && size == 1:
		text.WriteByte(data[0])
	case escaped && (char == '\u2028' || char == '\u2029'):
	default:
		for _, value := range utf16.Encode([]rune{char}) {
			playerUnit(text, value)
		}
	}
	return size
}

// playerHexEscape reads `\xHH` or `\uHHHH` at the `x` or `u` of data.
func playerHexEscape(data []byte, at int) (uint16, int, bool) {
	count := 2
	if data[at] == 'u' {
		count = 4
	}
	var value uint16
	for offset := 1; offset <= count; offset++ {
		digit, ok := playerHexDigit(data, at+offset)
		if !ok {
			return 0, 0, false
		}
		value = value<<4 | uint16(digit)
	}
	return value, count + 1, true
}

// playerUnicodeEscape reads `\u{H…}` at the `u` of data.
func playerUnicodeEscape(data []byte, at int) ([]uint16, int, bool) {
	end := bytes.IndexByte(data[at+2:], '}')
	if end < 0 {
		return nil, 0, false
	}
	value, digits := 0, 0
	for offset := at + 2; offset < at+2+end; offset++ {
		digit, ok := playerHexDigit(data, offset)
		if !ok {
			return nil, 0, false
		}
		value, digits = value<<4|int(digit), digits+1
	}
	if digits == 0 || value > 0x10FFFF {
		return nil, 0, false
	}
	if value <= 0xFFFF { // Stays a single unit, surrogate or not.
		return []uint16{uint16(value)}, end + 3, true
	}
	return utf16.Encode([]rune{rune(value)}), end + 3, true
}

// playerSimpleEscape holds the escapes that stand for one control character.
var playerSimpleEscape = map[byte]uint16{'b': 0x08, 'f': 0x0C, 'n': 0x0A, 'r': 0x0D, 't': 0x09, 'v': 0x0B}

// playerHexDigit reads a hexadecimal digit of data at the given position.
func playerHexDigit(data []byte, at int) (byte, bool) {
	if at >= len(data) {
		return 0, false
	}
	switch c := data[at]; {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
