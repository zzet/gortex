package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestFortranExtractor_ModernModule(t *testing.T) {
	src := []byte(`module shapes_mod
  implicit none
  private
  public :: area, Circle

  type :: Circle
    real :: radius
  end type Circle

contains

  pure function area(c) result(a)
    type(Circle), intent(in) :: c
    real :: a
    a = 3.14159 * c%radius * c%radius
  end function area

  subroutine describe(c)
    type(Circle), intent(in) :: c
    call print_circle(c)
  end subroutine describe
end module shapes_mod
`)
	e := NewFortranExtractor()
	require.Equal(t, "fortran", e.Language())

	res, err := e.Extract("shapes.f90", src)
	require.NoError(t, err)

	modules, types, funcs := 0, 0, 0
	for _, n := range res.Nodes {
		switch {
		case n.Kind == graph.KindType && n.Meta != nil && n.Meta["fortran_kind"] == "module":
			modules++
		case n.Kind == graph.KindType:
			types++
		case n.Kind == graph.KindFunction:
			funcs++
		}
	}
	assert.GreaterOrEqual(t, modules, 1, "shapes_mod")
	assert.GreaterOrEqual(t, types, 1, "Circle type")
	assert.GreaterOrEqual(t, funcs, 2, "area function + describe subroutine")

	calls := 0
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls++
		}
	}
	assert.GreaterOrEqual(t, calls, 1, "call print_circle(c) must produce a call edge")
}

func TestFortranExtractor_Program(t *testing.T) {
	src := []byte(`program main
  use shapes_mod
  implicit none
  print *, "hello"
end program main
`)
	res, err := NewFortranExtractor().Extract("m.f90", src)
	require.NoError(t, err)

	var gotProgram, gotUse bool
	for _, n := range res.Nodes {
		if n.Name == "main" && n.Meta != nil && n.Meta["fortran_kind"] == "program" {
			gotProgram = true
		}
	}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImports && e.To == "unresolved::import::shapes_mod" {
			gotUse = true
		}
	}
	assert.True(t, gotProgram)
	assert.True(t, gotUse)
}

func TestFortranExtractor_EmptyInput(t *testing.T) {
	res, err := NewFortranExtractor().Extract("empty.f90", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// fortranOutline returns "kind name start-end" for each definition and
// "caller calls callee @line" or "imports module @line" for each edge.
func fortranOutline(t *testing.T, path, src string) (defs, edges []string) {
	t.Helper()
	res, err := NewFortranExtractor().Extract(path, []byte(src))
	require.NoError(t, err)
	for _, n := range res.Nodes[1:] {
		kind := "type"
		if k, ok := n.Meta["fortran_kind"]; ok {
			kind = k.(string)
		}
		defs = append(defs, fmt.Sprintf("%s %s %d-%d", kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range res.Edges {
		switch e.Kind {
		case graph.EdgeCalls:
			edges = append(edges, fmt.Sprintf("%s calls %s @%d", e.From[len(path)+2:], e.To[len("unresolved::"):], e.Line))
		case graph.EdgeImports:
			edges = append(edges, fmt.Sprintf("imports %s @%d", e.To[len("unresolved::import::"):], e.Line))
		}
	}
	return defs, edges
}

func TestFortranExtractor_ABlockEndsAtItsOwnEnd(t *testing.T) {
	defs, edges := fortranOutline(t, "solver.f90", `module solver
  use, intrinsic :: iso_fortran_env, only: real64
  use :: grid
  implicit none

  type, extends(base) :: state
    real :: x
  end type state
contains
  subroutine run(s, n)
    type(state) :: s
    if (n > 0) then
      call prepare(s)
    end if
    do i = 1, n
      if (s%x > 0) call step(s)
    end do
    select type (s)
    type is (state)
      call report
    end select
    call finish(s)
  contains
    subroutine step(s)
      block
        call advance(s)
      end block
      call check(s)
    end subroutine step
  end subroutine run

  pure function norm(s)
    if (s%x < 0) then
      norm = -s%x
    end if
  end function
  subroutine last
  end
end module solver
`)
	assert.Equal(t, []string{
		"module solver 1-39", "type state 6-8", "subroutine run 10-30", "subroutine step 24-29",
		"function norm 32-36", "subroutine last 37-38",
	}, defs)
	assert.Equal(t, []string{
		"imports iso_fortran_env @2", "imports grid @3",
		"run calls prepare @13", "run calls step @16", "run calls report @20", "run calls finish @22",
		"step calls advance @26", "step calls check @28",
	}, edges)
}

func TestFortranExtractor_Headers(t *testing.T) {
	for header, want := range map[string]string{
		"subroutine f":                                         "subroutine f 1-2",
		"SUBROUTINE f(a, b)":                                   "subroutine f 1-2",
		"pure recursive subroutine f(a)":                       "subroutine f 1-2",
		"module subroutine f(a) bind(c, name=\"f_c\")":         "subroutine f 1-2",
		"attributes(device) subroutine f(a)":                   "subroutine f 1-2",
		"real function f(x)":                                   "function f 1-2",
		"real(kind=8) function f(x)":                           "function f 1-2",
		"real(kind=selected_real_kind(15, 307)) function f(x)": "function f 1-2",
		"real*8 function f(x)":                                 "function f 1-2",
		"double precision function f(x)":                       "function f 1-2",
		"DOUBLEPRECISION FUNCTION f(x)":                        "function f 1-2",
		"character(len=*) function f(x)":                       "function f 1-2",
		"character*(*) function f(x)":                          "function f 1-2",
		"type(point) pure elemental function f(x)":             "function f 1-2",
		"module pure integer(int64) function f() result(n)":    "function f 1-2",
		"module procedure f":                                   "procedure f 1-2",
		"type f":                                               "type f 1-2",
		"type :: f":                                            "type f 1-2",
		"type, public, abstract, extends(base) :: f":           "type f 1-2",
		"type, bind(c) :: f":                                   "type f 1-2",
		"type :: f(k, n)":                                      "type f 1-2",
		"program f":                                            "program f 1-2",
		"real functions(10)":                                   "",
		"x = function (y)":                                     "",
		"type(point) :: f":                                     "",
		"type is (integer)":                                    "",
		"module procedure f, g":                                "",
		"end = 5":                                              "",
	} {
		t.Run(header, func(t *testing.T) {
			end := "\nend"
			if strings.HasPrefix(want, "type") {
				end = "\nend type"
			}
			defs, _ := fortranOutline(t, "a.f90", header+end)
			if want == "" {
				assert.Empty(t, defs)
				return
			}
			assert.Equal(t, []string{want}, defs)
		})
	}
}

func TestFortranExtractor_FixedForm(t *testing.T) {
	defs, edges := fortranOutline(t, "LU.F", `C     call comment
      SUBROUTINE DGESV( N, NRHS,
     $                  INFO )
*     end of the header
      IF( N.LT.0 ) THEN
         CALL XERBLA( 'DGESV ', -INFO )
      ENDIF
#ifdef BLOCKED
      CALL DGETRF( N,
     &             'call one', INFO )
#endif
   10 CALL DLASWP
      WRITE(*,*) 'it''s; call two', "
     1 call three"
      IF( INFO.EQ.0 )
     +   CALL DGETRS( 'N', N )
      GO TO 10
      END
c
	DOUBLE PRECISION FUNCTION DNRM2(N,
	1	X)
	CALL SCALE(N)
	END
`)
	assert.Equal(t, []string{"subroutine DGESV 2-18", "function DNRM2 20-23"}, defs)
	assert.Equal(t, []string{
		"DGESV calls XERBLA @6", "DGESV calls DGETRF @9", "DGESV calls DLASWP @12", "DGESV calls DGETRS @15",
		"DNRM2 calls SCALE @22",
	}, edges)
}

func TestFortranExtractor_FreeFormStatements(t *testing.T) {
	_, edges := fortranOutline(t, "a.f90", `subroutine run(a, & ! call one
    ! call two

    & b)
  print *, "call three &
    & call four", 'it''s ! call five' ; call first(a) ; if (a > (b)) call second
  ! call six &
  call &
    third(b)
  call obj%draw(a)
  recall = 1; call run(a, b)
  open: if (a > 0) then; call fourth(a); end if
end subroutine
use grid
`)
	assert.Equal(t, []string{
		"run calls first @5", "run calls second @5", "run calls third @8", "run calls fourth @12", "imports grid @14",
	}, edges)
}

func TestFortranExtractor_InterfacesAndSubmodules(t *testing.T) {
	defs, edges := fortranOutline(t, "a.f90", `module m
  interface
    module subroutine solve(x)
      real :: x
    end subroutine solve
    integer function c_open(name) bind(c)
      import
    end function
  end interface
  interface operator(+)
    module procedure add
  end interface operator(+)
  abstract interface
    subroutine callback
    end subroutine
  end interface
end module
submodule (m:parent) impl
contains
  module procedure solve
    if (x > 0) call improve(x)
  end procedure solve
end submodule impl
`)
	assert.Equal(t, []string{
		"module m 1-17", "submodule impl 18-23", "procedure solve 20-22", "function c_open 6-8", "subroutine callback 14-15",
	}, defs)
	assert.Equal(t, []string{"imports m @18", "solve calls improve @21"}, edges)
}

func TestFortranExtractor_UnbalancedBlocks(t *testing.T) {
	defs, edges := fortranOutline(t, "a.F90", `module m
contains
#ifdef MPI
  subroutine send(x, comm)
#else
  subroutine send(x)
#endif
    if (x > 0) then
      call pack(x)
    end if
  end subroutine send
  subroutine open_ended
    call one
  subroutine next
    call two
  end subroutine next
end module m
end
end subroutine
subroutine tail
  call three
`)
	assert.Equal(t, []string{
		"module m 1-17", "subroutine send 4-11", "subroutine open_ended 12-13", "subroutine next 14-16", "subroutine tail 20-22",
	}, defs)
	assert.Equal(t, []string{
		"send calls pack @9", "open_ended calls one @13", "next calls two @15", "tail calls three @21",
	}, edges)
}

func TestFortranExtractor_ColumnsAfter72AreNoCodeInFixedForm(t *testing.T) {
	src := ""
	for i, line := range []string{
		"      PROGRAM P",
		"      CALL FOO",
		"      CALL A_LONG_NAME_THAT_ENDS_IN_COLUMN_72_AND_GOES_ON_IN_THE_NEXT_LI",
		"     1NE(X)",
		"      CALL",
		"     1BAR(X)",
		"      END",
		"      SUBROUTINE FOO",
		"\tCALL BAR(1)",
		"C     A COMMENT",
		"      END",
		"      MODULE M",
		"      END",
	} {
		// The sequence number of the punched card.
		width := 72
		if line[0] == '\t' {
			width = 67
		}
		src += fmt.Sprintf("%-*s%08d\n", width, line, i*10)
	}
	for _, path := range []string{"a.f", "a.FOR"} {
		defs, edges := fortranOutline(t, path, src)
		assert.Equal(t, []string{"program P 1-7", "subroutine FOO 8-11", "module M 12-13"}, defs)
		assert.Equal(t, []string{
			"P calls FOO @2", "P calls A_LONG_NAME_THAT_ENDS_IN_COLUMN_72_AND_GOES_ON_IN_THE_NEXT_LINE @3",
			"P calls BAR @5", "FOO calls BAR @9",
		}, edges)
	}
}

func TestFortranExtractor_ContinuedWords(t *testing.T) {
	defs, edges := fortranOutline(t, "a.f90", `pure&
subroutine one(a)
  call&
    two(a)
  call th&
    &ree(a)
end &
  & subroutine one
`)
	assert.Equal(t, []string{"subroutine one 1-8"}, defs)
	assert.Equal(t, []string{"one calls two @3", "one calls three @5"}, edges)
}

func TestFortranExtractor_AMacroBeforeAHeader(t *testing.T) {
	defs, _ := fortranOutline(t, "a.F90", `PURE_ON_CPU function f(x)
end function
DEVICE elemental real(dp) function g(x)
end function
DEVICE subroutine s
end subroutine
`)
	assert.Equal(t, []string{"function f 1-2", "function g 3-4", "subroutine s 5-6"}, defs)
}

// Two procedures can have the same name when they are inside different ones.
func TestFortranExtractor_InternalProceduresWithTheSameName(t *testing.T) {
	defs, edges := fortranOutline(t, "a.f90", `subroutine a
contains
  subroutine helper
    call one()
  end subroutine
end subroutine
subroutine b
contains
  subroutine helper
    call two()
  end subroutine
end subroutine
`)
	assert.Equal(t, []string{
		"subroutine a 1-6", "subroutine helper 3-5", "subroutine b 7-12", "subroutine helper 9-11",
	}, defs)
	assert.Equal(t, []string{"helper calls one @4", "helper_L9 calls two @10"}, edges)
}
