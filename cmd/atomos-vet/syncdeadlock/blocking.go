package syncdeadlock

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// Facts use exported strings so the vet driver can encode them across packages.
type dependencyFact struct{ Edges [][6]string }

func (*dependencyFact) AFact()         {}
func (*dependencyFact) String() string { return "atomos synchronous dependencies" }

func publishEdges(pass *analysis.Pass, graph map[serviceMethod]map[serviceMethod]callEdge) {
	var summary dependencyFact
	for _, a := range sortedNodes(graph) {
		for _, b := range sortedNeighbors(graph[a]) {
			summary.Edges = append(summary.Edges, [6]string{a.service, a.kind, a.method, b.service, b.kind, b.method})
		}
	}
	if len(summary.Edges) > 0 {
		pass.ExportPackageFact(&summary)
	}
}

// Join sibling packages at their common application entry point. Only report
// cycles spanning multiple implementation packages. Local ones are reported
// at their actual call sites by the main pass.
func importedCycles(pass *analysis.Pass, local map[serviceMethod]map[serviceMethod]callEdge) {
	if pass.Pkg.Name() != "main" || len(pass.Files) == 0 {
		return
	}
	graph := map[serviceMethod]map[serviceMethod]callEdge{}
	owners := map[serviceMethod]string{}
	for _, fact := range pass.AllPackageFacts() {
		for _, e := range fact.Fact.(*dependencyFact).Edges {
			a, b := serviceMethod{e[0], e[1], e[2]}, serviceMethod{e[3], e[4], e[5]}
			if graph[a] == nil {
				graph[a] = map[serviceMethod]callEdge{}
			}
			graph[a][b] = callEdge{}
			owners[a] = fact.Package.Path()
		}
	}
	for a, edges := range local {
		graph[a] = edges
		owners[a] = pass.Pkg.Path()
	}
	cycles := map[string][]serviceMethod{}
	for _, v := range sortedNodes(graph) {
		collectCycleDFS(v, v, graph, map[serviceMethod]bool{}, cycles, []serviceMethod{v})
	}
	for _, k := range sortedCycleKeys(cycles) {
		c := cycles[k]
		for _, v := range c[1:] {
			if owners[v] != owners[c[0]] {
				pass.Reportf(pass.Files[0].Package, "potential cross-package sync deadlock: %s", joinNames(c, "→"))
				break
			}
		}
	}
}

// Check direct statements only. Skip asynchronous closures and selects with
// alternative paths. A deferred Unlock still holds the lock until return.
func blockingCalls(pass *analysis.Pass, h handlerDecl) {
	held := map[types.Object]bool{}
	ast.Inspect(h.fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.GoStmt, *ast.FuncLit, *ast.SelectStmt, *ast.DeferStmt:
			return false
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				pass.Reportf(n.Pos(), "blocking channel receive in actor handler; prefer a mailbox continuation")
			}
		case *ast.CallExpr:
			if len(held) > 0 {
				if _, ok := syncCallTarget(pass, n); ok {
					pass.Reportf(n.Pos(), "blocking actor call while a mutex may be held")
				}
			}
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name == "Await" {
				pass.Reportf(n.Pos(), "blocking Await in actor handler; prefer a mailbox continuation")
			}
			if fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "sync" {
				var key types.Object
				switch x := sel.X.(type) {
				case *ast.Ident:
					key = pass.TypesInfo.ObjectOf(x)
				case *ast.SelectorExpr:
					key = pass.TypesInfo.ObjectOf(x.Sel)
				}
				if key != nil {
					switch sel.Sel.Name {
					case "Lock", "RLock":
						held[key] = true
					case "Unlock", "RUnlock":
						delete(held, key)
					}
				}
			}

		}
		return true
	})
}
