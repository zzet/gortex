package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSASExtractor_Basics(t *testing.T) {
	src := []byte(`libname mylib '/data/mylib';
%include 'common.sas';

data sales;
    set mylib.rawsales;
run;

proc means data=sales;
    var amount;
run;

%macro summarize(ds);
    proc print data=&ds;
    run;
%mend summarize;
`)
	e := NewSASExtractor()
	require.Equal(t, "sas", e.Language())

	res, err := e.Extract("demo.sas", src)
	require.NoError(t, err)

	var gotSales, gotMeans, gotMacro bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "sales":
			gotSales = n.Kind == graph.KindVariable
		case "means":
			gotMeans = n.Kind == graph.KindFunction
		case "summarize":
			gotMacro = n.Kind == graph.KindFunction
		}
	}
	var gotIncludeImport, gotLibImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::common.sas" {
			gotIncludeImport = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::mylib" {
			gotLibImport = true
		}
	}
	assert.True(t, gotSales)
	assert.True(t, gotMeans)
	assert.True(t, gotMacro)
	assert.True(t, gotIncludeImport)
	assert.True(t, gotLibImport)
}

func TestSASExtractor_EmptyInput(t *testing.T) {
	res, err := NewSASExtractor().Extract("e.sas", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// sasFacts returns "name start-end" of each declaration, "caller -> callee@line"
// of each call and "import module@line" of each import.
func sasFacts(t *testing.T, src string) []string {
	t.Helper()
	res, err := NewSASExtractor().Extract("f.sas", []byte(src))
	require.NoError(t, err)
	var got []string
	for _, n := range res.Nodes {
		if n.Kind != graph.KindFile {
			got = append(got, fmt.Sprintf("%s %d-%d", n.Name, n.StartLine, n.EndLine))
		}
	}
	for _, ed := range res.Edges {
		switch ed.Kind {
		case graph.EdgeCalls:
			got = append(got, fmt.Sprintf("%s -> %s@%d", strings.TrimPrefix(ed.From, "f.sas::"), strings.TrimPrefix(ed.To, "unresolved::"), ed.Line))
		case graph.EdgeImports:
			got = append(got, fmt.Sprintf("import %s@%d", strings.TrimPrefix(ed.To, "unresolved::import::"), ed.Line))
		}
	}
	return got
}

func TestSASExtractor_Comments(t *testing.T) {
	assert.Equal(t, []string{
		"sales 9-13", "report 14-20",
		"import /data/*/x.sas@7",
		"report -> show@16", "report -> done@19",
	}, sasFacts(t, `/* old:
data unused;
%include 'gone.sas';
*/
* Don't use
proc means;
%include '/data/*/x.sas';

data sales;
  x = 2
    * y; * run;
  z = "it's /* text";
run;
%macro report(ds);
  %* %unused(1);
  %show(&ds) /* %unused(2) */
  * %mend;
  /**/
  %done(1)
%mend report;
`))
}

func TestSASExtractor_MacroCalls(t *testing.T) {
	assert.Equal(t, []string{
		"all 1-9",
		"all -> setup@2", "all -> load@4", "all -> finish@8",
	}, sasFacts(t, `%macro all(n);
  %setup;
  %do i = 1 %to %eval(&n + 1);
    %load(%sysfunc(cats(a, &i)))
    %if (&i > 3) %then %do;
      %return;
    %end;
    %finish ;
%mend;
`))
}

func TestSASExtractor_CallsInStrings(t *testing.T) {
	assert.Equal(t, []string{
		"print 1-10",
		"print -> bare@2", "print -> double@3", "print -> nested@5",
		"print -> after@6", "print -> marked@7", "print -> data@8",
	}, sasFacts(t, `proc print data=a;
  %bare;
  title "double %double;";
  title 'literal %helper; "%helper;"';
  title "it's 'nested %nested;'";
  title 'it''s %helper(1);'; %after;
  title %str(%'%marked;%');
  x = don't %data;
  y = '100%';
run;
`))
}

func TestSASExtractor_CallsInExecutedStrings(t *testing.T) {
	assert.Equal(t, []string{
		"print 1-17",
		"print -> mkdir@2", "print -> tree@4", "print -> made@6",
		"print -> grouped@7", "print -> chosen@8", "print -> sub@9", "print -> value@10",
	}, sasFacts(t, `proc print data=a;
  if x='%text(1)' then call execute('%mkdir('!!path!!')');
  title '%text(2)';
  CALL  EXECUTE ('%tree(root='
    !!cats(path,"/",name)!!",depth=1)");
  call execute(cats('%nrstr(%made(', name, '))'));
  call execute(('%grouped(' || x) || ')');
  call execute(ifc(x > 1, '%chosen(1)', ''));
  rc=%sysfunc(dosubl('%sub(1)'));
  y=resolve('%value(1)');
  call execute(put(index(code, '%text(3)'), 8.) || ')'); put '%text(4)';
  call execute(code); y='%text(5)';
  call symputx('a', '%text(6)');
  put 'call execute(' '%text(7)';
  /* call execute( */ put '%text(8)';
  z=execute('%text(9)') + my_execute('%text(10)');
run;
`))
}

func TestSASExtractor_UnfinishedText(t *testing.T) {
	for _, tail := range []string{"/*", "/* x", "* x", "%* x", "'x", `"`, "/", "%", "*"} {
		assert.Equal(t, []string{"a 1-2"}, sasFacts(t, "data a;\nrun; "+tail), tail)
	}
}
