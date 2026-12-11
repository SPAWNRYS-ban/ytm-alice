package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

func fixtureBody(t *testing.T, player string) []js.IStmt {
	t.Helper()
	program, err := js.Parse(parse.NewInputString(player), js.Options{})
	if err != nil {
		t.Fatal(err)
	}
	call := program.List[len(program.List)-1].(*js.ExprStmt).Value.(*js.CallExpr)
	return call.X.(*js.GroupExpr).X.(*js.FuncDecl).Body.List[1:]
}

// fixtureSolutions lists the URL builders of a player.
func fixtureSolutions(t *testing.T, player string) []playerSolver {
	t.Helper()
	return playerGetSolutions(fixtureBody(t, player))
}

// fixtureUnits lists the UTF-16 code units of a text as playerString writes them.
func fixtureUnits(text string) []rune {
	var units []rune
	for _, unit := range text {
		if unit >= 0x3D800 && unit <= 0x3DFFF { // A surrogate kept in plane 3.
			unit -= 0x30000
		}
		units = append(units, unit)
	}
	return units
}

func fixtureExpression(t *testing.T, source string) js.IExpr {
	t.Helper()
	program, err := js.Parse(parse.NewInputString("("+source+");"), js.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return program.List[0].(*js.ExprStmt).Value.(*js.GroupExpr).X
}

func TestPlayerPoolFromSplitStringAndArray(t *testing.T) {
	array := "g.d=['x','alr','yes','q','set','transform'" + strings.Repeat(",'p'", 495) + "];"
	for _, test := range []struct {
		statement string
		pool      *playerPool
	}{
		{"g.d='x}alr}yes}q}set}transform'.split('}');", &playerPool{4, 5, 3}},
		{`g.d="a,b,set,c,alr,yes".split(",");`, &playerPool{2, 6, 1}},
		{`var d='\x61lr}yes}set'.split('}');`, &playerPool{2, 2, 1}},
		{"g.d='yes}set}alr'.split(\"}\");", &playerPool{1, 3, 2}},
		{"var d='p',e='x}alr}yes}set'.split('}');", &playerPool{3, 2, 3}},
		{array, &playerPool{4, 5, 3}},
		{"g.d=[...'x}alr}yes}set'.split('}')];", nil},
		{"g.d='alr}yes'.split('}');", nil},
		{"g.d='x}alr}yes}q}set'.split();", nil},
		{"g.d='x}alr}yes}set'.split('}', 1);", nil},
		{"g.d='x}alr}yes}set';", nil},
		{"g.d=pad('x}alr}yes}set');", nil},
		{"g.d=x.split('}');", nil},
		{"g.d='x}alr}yes}set'.join('}');", nil},
		{"g.d=['x','alr','yes','set'];", nil},
	} {
		pool := playerExtractArray(fixtureBody(t, fixturePoolPlayer(test.statement)))
		switch {
		case pool == nil && test.pool != nil, pool != nil && test.pool == nil:
			t.Errorf("%s: got %v, want %v", test.statement, pool, test.pool)
		case pool != nil && *pool != *test.pool:
			t.Errorf("%s: got %v, want %v", test.statement, *pool, *test.pool)
		}
	}
}

func TestPlayerPoolIsSoughtInFirstThirtyStatementsOnly(t *testing.T) {
	// With the directive, the pool is statement 1 + count of what preprocessing keeps.
	for _, count := range []int{27, 28, 29} {
		player := fixturePoolPlayer(strings.Repeat("g.n;", count) + "g.d='x}alr}yes}q}set'.split('}');")
		if found := playerExtractArray(fixtureBody(t, player)) != nil; found != (count < 29) {
			t.Errorf("pool in statement %d: found %v", count+1, found)
		}
	}
}

// fixturePoolBuilder defines the URL builder of a miniature `_tcl` player; %s receives
// its first statement(s), which compute the index `e`. The pools of fixturePoolSplit
// put "set" at 4, "alr" at 1 and "yes" at 2, so the hidden call matches when e is 13.
const fixturePoolBuilder = "var dec=function(a){%svar u=new g.Lm(a,!0);u[g.d[e^9]](g.d[e^12],g.d[e^15]);return u};"

// yt-dlp/ejs turns the statement that computes the index into the assignment that
// selects "set" (resolveOp).
func TestPlayerPoolSolverAssignment(t *testing.T) {
	for _, test := range []struct{ statements, code string }{
		{"var e=g.B[1]%97;", "g.B[1] = 13"},
		{"var e=g.B[1]%7;", "g.B[1] = 20"},
		{"var e=(g.B[1])%97;", "g.B[1] = 13"},
		{"var e=97^g.B[1];", "g.B[1] = 108"},
		{"var e=g.B[1]+5;", "g.B[1] = 8"},
		{"var e=5+g.B[1];", "g.B[1] = 8"},
		{"var e=g.B[1]-5;", "g.B[1] = 18"},
		{"var e=5-g.B[1];", "g.B[1] = -8"},
		{"var e=g.B[1]&255;", "g.B[1] = 13"},
		{"var e=g.B[1]|0;", "g.B[1] = 13"},
		{"var e=g.B[1];", "g.B[1] = 13"},
		{"e=g.B[1]%97;", "g.B[1] = 13"},
		{"var e,x=g.B[2]%50;", "g.B[2] = 13"},
		{"var e=g.B[1]<<3;var f=g.B[2]%50;", "g.B[2] = 13"},
	} {
		player := fixturePoolPlayer(fixturePoolSplit + "g.B=[];" + fmt.Sprintf(fixturePoolBuilder, test.statements))
		solutions := fixtureSolutions(t, player)
		if len(solutions) != 1 || solutions[0].code != test.code || solutions[0].args != nil {
			t.Errorf("%s: got %+v, want code %q", test.statements, solutions, test.code)
		}
	}
}

func TestPlayerPoolSolverNeedsIndexInFirstFiveStatements(t *testing.T) {
	for _, before := range []int{3, 4, 5} {
		player := fixturePoolPlayer(fixturePoolSplit + "g.B=[];" + fmt.Sprintf(fixturePoolBuilder, strings.Repeat("var x=1;", before)+"var e=g.B[1]%97;"))
		if got := len(fixtureSolutions(t, player)); got != map[int]int{3: 1, 4: 1, 5: 0}[before] {
			t.Errorf("index computed in statement %d: got %d solutions", before+1, got)
		}
	}
}

// The solver may also pass the indexes to a builder that computes them itself
// (findArgs). The first matching call in walk order wins.
func TestPlayerPoolSolverArguments(t *testing.T) {
	builder := "var dec=function(k,off,a,b,c){var e=(k^off)%97;var u=new g.Lm(a,!0);u[g.d[e^9]](g.d[e^12],g.d[e^15]);return u};"
	for _, test := range []struct {
		calls string
		args  []float64
	}{
		{"var x=function(){return dec(5,8,u)};", []float64{5, 8}},
		{"var x=function(){return dec(6,7,u)};", []float64{6, 7}},
		{"var x=function(){return dec(20,7,u)};", []float64{20, 7}},
		{"var x=function(){return dec(13,u)};", []float64{13}},
		{"var x=function(){return dec(1,2,u)};var y=function(){return dec(5,8,u)};", []float64{5, 8}},
		{"var x=function(){return dec(13,0,u)};", []float64{13, 0}},
		{"var x=function(){return (0,dec)(5,8,u)};", []float64{5, 8}},
		{"var x=function(){return g.dec(5,8,u)};", []float64{5, 8}},
		{"var x=function(){if(1){for(;;){return dec(5,8,u)}}};", []float64{5, 8}},
		{"var x=function(){return dec(k,8,u)};", nil},
		{"var x=function(){return dec('5',8,u)};", nil},
		{"var x=function(){return dec(5)};", nil},
		{"var x=function(){return dec(5,u[8])};", nil},
		{"var x=function(){return dec(...q)};", nil},
		{"var x=function(){return other(5,8,u)};", nil},
		{"var x=function(){return dec};", nil},
	} {
		player := fixturePoolPlayer(fixturePoolSplit + "g.B=[];" + builder + test.calls)
		solutions := fixtureSolutions(t, player)
		if test.args == nil {
			if len(solutions) != 0 {
				t.Errorf("%s: got %+v, want no solver", test.calls, solutions)
			}
		} else if len(solutions) != 1 || !slices.Equal(solutions[0].args, test.args) {
			t.Errorf("%s: got %+v, want arguments %v", test.calls, solutions, test.args)
		}
	}
}

func TestPlayerPoolSolverWithoutXor(t *testing.T) {
	for _, call := range []string{"u[g.d[4]](g.d[1],g.d[2]);", "u[g.d[(4)]](g.d[1],g.d[2]);", "u[g.d[g.k[4]]](g.d[1],g.d[2]);"} {
		player := fixturePoolPlayer(fixturePoolSplit + "g.B=[];var dec=function(a){var u=new g.Lm(a,!0);" + call + "return u};")
		solutions := fixtureSolutions(t, player)
		if len(solutions) != 1 || solutions[0].code != "" || solutions[0].args != nil {
			t.Errorf("%s: got %+v, want a plain solver", call, solutions)
		}
	}
}

func TestPlayerPoolSolverIsNotGuessed(t *testing.T) {
	for _, test := range []struct {
		offsets [3]int
		built   bool
	}{
		{[3]int{9, 12, 15}, true},
		{[3]int{9, 12, 16}, false}, // alr ^ yes is 3 in the pool, not 4
		{[3]int{9, 13, 14}, false}, // set ^ alr is 5 in the pool, not 4
	} {
		player := fixturePoolPlayer(fmt.Sprintf("g.d='x}alr}yes}q}set'.split('}');g.B=[];var dec=function(a){var e=g.B[1]%%97;var u=new g.Lm(a,!0);u[g.d[e^%d]](g.d[e^%d],g.d[e^%d]);return u};", test.offsets[0], test.offsets[1], test.offsets[2]))
		if got := len(fixtureSolutions(t, player)); (got == 1) != test.built {
			t.Errorf("offsets %v: got %d solutions", test.offsets, got)
		}
	}
}

func TestPlayerPoolSolverNeedsAnObjectMadeWithTrue(t *testing.T) {
	for _, test := range []struct {
		construction string
		built        bool
	}{
		{"var u=new g.Lm(a,!0);", true},
		{"var u=new g.Lm(a,true);", true},
		{"var u=new g.Lm(a,(true));", true},
		{"var u=new g.Lm(a,!0),v=new g.Q(1);", true},
		{"var u=new g.Lm(a,1);", false},
		{"var u=new g.Lm(a,!1);", false},
		{"var u=new g.Lm(a,!1,x);", false},
		{"var u=new g.Lm(a);", false},
		{"var u=g.Lm(a,!0);", false},
	} {
		player := fixturePoolPlayer(fixturePoolSplit + "g.B=[];var dec=function(a){var e=g.B[1]%97;" + test.construction + "u[g.d[e^9]](g.d[e^12],g.d[e^15]);return u};")
		if got := len(fixtureSolutions(t, player)); (got == 1) != test.built {
			t.Errorf("%s: got %d solutions", test.construction, got)
		}
	}
}

// The searches above return the first match, so the walk must visit calls in the
// order yt-dlp/ejs gets from Object.values over meriyah's nodes. fixtureMeriyahOrder
// was produced with meriyah 7.4.2, the version yt-dlp/ejs 0.9.0 uses.
func TestPlayerWalkFollowsMeriyahOrder(t *testing.T) {
	var calls []string
	walkPlayer(fixtureBody(t, fixtureOrderPlayer), func(node js.INode) bool {
		if call, ok := node.(*js.CallExpr); ok {
			if name, ok := playerIdentifier(call.X); ok {
				calls = append(calls, name)
			}
		}
		return true
	})
	if got := strings.Join(calls, " "); got != fixtureMeriyahOrder {
		t.Fatalf("calls in visit order:\n got %s\nwant %s", got, fixtureMeriyahOrder)
	}
}

func TestPlayerNumberText(t *testing.T) {
	for _, test := range numberTexts {
		number, ok := playerNumber(fixtureExpression(t, test.source))
		if !ok || playerNumberText(number) != test.text {
			t.Errorf("%s: got %s %v, want %s", test.source, playerNumberText(number), ok, test.text)
		}
	}
	for _, source := range []string{"1n", "-1", "Infinity", "NaN", "'1'", "a", "true"} {
		if _, ok := playerNumber(fixtureExpression(t, source)); ok {
			t.Errorf("%s: read as a number", source)
		}
	}
}

func TestPlayerStringUnits(t *testing.T) {
	for _, test := range stringTexts {
		text, ok := playerString(fixtureExpression(t, test.source))
		if units := fixtureUnits(text); !ok || !slices.Equal(units, test.units) {
			t.Errorf("%q: got %x %v, want %x", test.source, units, ok, test.units)
		}
	}
	for _, source := range []string{"`tpl`", "1", "a", "tag`x`"} {
		if _, ok := playerString(fixtureExpression(t, source)); ok {
			t.Errorf("%s: read as a string", source)
		}
	}
}

func TestPlayerPrototypeHelpers(t *testing.T) {
	helpers := playerFindPrototypeHelpers(fixtureBody(t, fixturePoolPlayer(
		"a=function(x){x.prototype.y=function(){}};b=function(x){x.prototype={}};c=function(x){other.x=1};d=function(x){[x]=1};e.c=function(x){f.prototype=1};g['h']=function(x){f.prototype=1};")))
	if len(helpers) != 2 {
		t.Fatalf("got %d helpers, want b and e.c", len(helpers))
	}
	for _, test := range []struct {
		callee string
		kept   bool
	}{
		{"b", true}, {"(b)", true}, {"e.c", true}, {"e[c]", true},
		{"a", false}, {"e.d", false}, {"e['c']", false}, {"e.c.d", false}, {"f", false}, {"x.c", false}, {"x.y.z", false},
	} {
		kept := slices.ContainsFunc(helpers, func(helper playerCallTarget) bool {
			return helper.matches(fixtureExpression(t, test.callee))
		})
		if kept != test.kept {
			t.Errorf("%s: kept %v", test.callee, kept)
		}
	}
}

// fixtureOrderPlayer puts calls where the walk order differs from a simple source scan.
var fixtureOrderPlayer = fixturePoolPlayer(`do a1(); while (a2());
for (b0().x in b2()) { b3(); }
for (c0().y of c2()) { c3(); }
x(y(), z[w()]);
` + "`" + `t${u()}${v()}` + "`" + `; tag` + "`" + `w1${w2()}` + "`" + `;
cond ? x1() : x2();
class K { static { s1() } m(p = s2()) { s3() } f = s4(); static #h = s5(); }
try { t1() } catch ({a = t2()}) { t3() } finally { t4() }
new N(n1(), n2()); new M;
switch (sw1()) { case sw2(): sw3(); }
label: l1();
obj = { [k1()]: v1(), m2() {}, ...sp1(), shorthand, get g1() { return g2(); } };
arr = [a1b(), , ...a2b()];
(function* gen(){ yield y1(); yield* y2(); })();
async function af(){ await aw1(); }
let [qq = q1()] = 0, { [q2()]: { [q3()]: q4 = q6() } = q5() } = 0;
if (i1()) i2(); else if (i3()) i4();
while (wh1()) wh2();
for (f1(); f2(); f3()) f4();
h1() || h2(), h3();
delete h4().x; typeof h5(); void h6(); -h7(); !h8(); h9()?.x; h10()?.();
(function (i1b){ i1b(); })(i2b);
(() => i3b())(i4b);
obj?.x?.y?.();
new.target;
var rest = function(q7, ...q8) {};
`)

const fixtureMeriyahOrder = "a1 a2 b3 b0 b2 c0 c2 c3 x y w u v w2 x1 x2 s1 s2 s3 s4 s5 t1 t2 t3 t4 n1 n2 sw1 sw2 sw3 l1 k1 v1 sp1 g2 a1b a2b y1 y2 aw1 q1 q2 q3 q6 q5 i1 i2 i3 i4 wh1 wh2 f1 f2 f3 f4 h1 h2 h3 h4 h5 h6 h7 h8 h9 h10 i1b i3b"

// Expected values of the literal readers, as Node 24 prints them with String() and charCodeAt().
var (
	// source, JavaScript's String() of the number literal
	numberTexts = []struct{ source, text string }{
		{"0", "0"},
		{"1", "1"},
		{"7", "7"},
		{"0x1A", "26"},
		{"0Xff", "255"},
		{"0o17", "15"},
		{"0b11", "3"},
		{"1e3", "1000"},
		{"1E21", "1e+21"},
		{".5", "0.5"},
		{"1.5", "1.5"},
		{"1_000", "1000"},
		{"0.000001", "0.000001"},
		{"0.0000001", "1e-7"},
		{"100", "100"},
		{"1e15", "1000000000000000"},
		{"1e16", "10000000000000000"},
		{"1e20", "100000000000000000000"},
		{"1e21", "1e+21"},
		{"123456789012345680000", "123456789012345680000"},
		{"9007199254740993", "9007199254740992"},
		{"123456789012345678901234567890", "1.2345678901234568e+29"},
		{"0.1", "0.1"},
		{"1e-7", "1e-7"},
		{"1e-6", "0.000001"},
		{"1.5e300", "1.5e+300"},
		{"5e-324", "5e-324"},
		{"1.7976931348623157e308", "1.7976931348623157e+308"},
		{"0x20000000000001", "9007199254740992"},
		{"1e6", "1000000"},
		{"255", "255"},
	}
	// source, UTF-16 code units of the string literal
	stringTexts = []struct {
		source string
		units  []rune
	}{
		{"'a'", []rune{0x61}},
		{"\"b\"", []rune{0x62}},
		{"'\\x41'", []rune{0x41}},
		{"'\\u0042'", []rune{0x42}},
		{"'\\u{1F600}'", []rune{0xd83d, 0xde00}},
		{"'\\u{41}'", []rune{0x41}},
		{"'\\uD800'", []rune{0xd800}},
		{"'it\\'s'", []rune{0x69, 0x74, 0x27, 0x73}},
		{"\"q\\\"q\"", []rune{0x71, 0x22, 0x71}},
		{"'a\\\\b'", []rune{0x61, 0x5c, 0x62}},
		{"'\\n\\t\\r\\b\\f\\v\\0'", []rune{0xa, 0x9, 0xd, 0x8, 0xc, 0xb, 0x0}},
		{"'\\8\\9'", []rune{0x38, 0x39}},
		{"'\\101\\7'", []rune{0x41, 0x7}},
		{"'\\400'", []rune{0x20, 0x30}},
		{"'\\1'", []rune{0x1}},
		{"'line\\\ncont'", []rune{0x6c, 0x69, 0x6e, 0x65, 0x63, 0x6f, 0x6e, 0x74}},
		{"'\\u2028'", []rune{0x2028}}, {"'\\\u2028'", []rune{}},
		{"'\\z\\-'", []rune{0x7a, 0x2d}},
		{"'\\u{10FFFF}'", []rune{0xdbff, 0xdfff}},
		{"'\\x7e'", []rune{0x7e}},
		{"\"\\u00e9\\u0301\"", []rune{0xe9, 0x301}},
		{"'😀'", []rune{0xd83d, 0xde00}},
		{"'a\\\u2028b'", []rune{0x61, 0x62}}, {"'\\\u2029x'", []rune{0x78}},
		{"'\\0'", []rune{0x0}},
		{"'\\09'", []rune{0x0, 0x39}},
		{"\"\\'\"", []rune{0x27}},
		{"'\\\"'", []rune{0x22}},
		{"'\\u0041\\u0042\\u0043'", []rune{0x41, 0x42, 0x43}},
		{"''", []rune{}},
		{"'\\u{1F600}\\uD83D'", []rune{0xd83d, 0xde00, 0xd83d}},
		{"'\\c'", []rune{0x63}},
		{"'\\u{0}'", []rune{0x0}},
		{"'\\u{D800}'", []rune{0xd800}},
		{"'\\v'", []rune{0xb}},
		{"'\\u0000'", []rune{0x0}},
		{"'\\x2f'", []rune{0x2f}},
		{"'AB'", []rune{0x41, 0x42}},
	}
)
