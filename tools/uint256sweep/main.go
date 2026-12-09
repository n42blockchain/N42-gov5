// u256sweep: type-checked sweep for holiman/uint256 values reaching methods
// whose behaviour changed between v1.2.3 and v1.3.2.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const u256Pkg = "github.com/holiman/uint256"
const hexutilPkg = "github.com/n42blockchain/N42/common/hexutil"

var changedMethods = map[string]bool{
	"String": true, "MarshalText": true, "MarshalJSON": true,
	"UnmarshalText": true, "UnmarshalJSON": true, "SetFromHex": true,
	"DivMod": true, "MarshalSSZTo": true, "SetFromDecimal": true,
}

var arithMethods = map[string]bool{
	"Div": true, "Mod": true, "SDiv": true, "SMod": true, "MulMod": true, "AddMod": true,
	"Exp": true, "Lsh": true, "Rsh": true, "SRsh": true, "Sqrt": true, "Log10": true,
	"ExtendSign": true, "Byte": true, "MulDivOverflow": true, "Float64": true,
	"ToBig": true, "SetFromBig": true, "FromBig": true, "MustFromBig": true, "Mul": true,
	"MulOverflow": true, "Uint64WithOverflow": true, "Bytes32": true, "Bytes20": true,
	"WriteToSlice": true, "WriteToArray32": true, "WriteToArray20": true, "PaddedBytes": true,
	"EncodeRLP": true, "MarshalSSZ": true, "HashTreeRoot": true, "Squared": true, "Dec": true,
	"Hex": true, "Format": true, "MulModWithReciprocal": true, "Reciprocal": true, "PutUint256": true,
	"IntoBig": true, "FromDecimal": true, "FromHex": true, "MustFromHex": true, "MustFromDecimal": true,
}

var (
	fset           *token.FileSet
	hexEncTypes    = map[*types.TypeName]bool{} // types whose MarshalJSON calls hexutil.MarshalJSONHexU256
	out            []string
	prodViolations []string
	arith          = map[string]map[string]int{} // method -> pkg -> count
	arithLoc       = map[string][]string{}
)

func isU256(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == u256Pkg && n.Obj().Name() == "Int"
}

func isHexU256(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == hexutilPkg && n.Obj().Name() == "U256"
}

// marshalerOf returns the MarshalJSON/MarshalText method object of t (value or pointer method set).
func marshalerOf(t types.Type) *types.Func {
	for _, name := range []string{"MarshalJSON", "MarshalText"} {
		for _, tt := range []types.Type{t, types.NewPointer(t)} {
			if _, isPtr := types.Unalias(t).(*types.Pointer); isPtr && tt != t {
				continue
			}
			obj, _, _ := types.LookupFieldOrMethod(tt, true, nil, name)
			if f, ok := obj.(*types.Func); ok {
				return f
			}
		}
	}
	return nil
}

// walk reports every path from t to a uint256.Int.
// jsonMode: follow encoding/json semantics (stop at foreign custom marshalers,
// exported fields only, hex-encoded types skip their direct u256 fields).
func walk(t types.Type, path string, jsonMode bool, seen map[types.Type]bool, rep func(string)) {
	t = types.Unalias(t)
	if isU256(t) {
		rep(path)
		return
	}
	if p, ok := t.(*types.Pointer); ok && isU256(p.Elem()) {
		rep(path)
		return
	}
	if isHexU256(t) {
		return
	}
	if seen[t] {
		return
	}
	seen[t] = true
	skipDirect := false
	if jsonMode {
		if m := marshalerOf(t); m != nil {
			if m.Pkg() != nil && m.Pkg().Path() == u256Pkg {
				// promoted uint256 method via embedding
				rep(path + "(promoted " + m.Name() + ")")
				return
			}
			if n, ok := t.(*types.Named); ok && hexEncTypes[n.Obj()] {
				skipDirect = true
			} else if p, ok := t.(*types.Pointer); ok {
				if n, ok := types.Unalias(p.Elem()).(*types.Named); ok && hexEncTypes[n.Obj()] {
					skipDirect = true
				} else {
					return
				}
			} else {
				return
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		walk(u.Elem(), path, jsonMode, seen, rep)
	case *types.Slice:
		walk(u.Elem(), path+"[]", jsonMode, seen, rep)
	case *types.Array:
		walk(u.Elem(), path+"[]", jsonMode, seen, rep)
	case *types.Map:
		walk(u.Key(), path+"{key}", jsonMode, seen, rep)
		walk(u.Elem(), path+"{}", jsonMode, seen, rep)
	case *types.Chan:
		walk(u.Elem(), path+"<-", jsonMode, seen, rep)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i)
			if jsonMode {
				if !f.Exported() && !f.Embedded() {
					continue
				}
				if tag := reflect.StructTag(u.Tag(i)).Get("json"); tag == "-" {
					continue
				}
				if skipDirect {
					ft := types.Unalias(f.Type())
					if isU256(ft) {
						continue
					}
					if p, ok := ft.(*types.Pointer); ok && isU256(p.Elem()) {
						continue
					}
					if s, ok := ft.(*types.Slice); ok && isU256(s.Elem()) {
						continue
					}
				}
			}
			walk(f.Type(), path+"."+f.Name(), jsonMode, seen, rep)
		}
	}
}

func paths(t types.Type, jsonMode bool) []string {
	var r []string
	walk(t, "", jsonMode, map[types.Type]bool{}, func(p string) { r = append(r, p) })
	return r
}

func isIface(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Interface)
	return ok
}

func calleeName(info *types.Info, call *ast.CallExpr) string {
	fun := ast.Unparen(call.Fun)
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	if id != nil {
		if obj := info.Uses[id]; obj != nil {
			if fn, ok := obj.(*types.Func); ok {
				return fn.FullName()
			}
			return obj.Name()
		}
	}
	return types.ExprString(call.Fun)
}

func report(kind, pos string, msg string) {
	out = append(out, fmt.Sprintf("%s\t%s\t%s", kind, pos, msg))
}

func relpos(p token.Pos, root string) string {
	ps := fset.Position(p)
	return strings.TrimPrefix(ps.Filename, root+"/") + fmt.Sprintf(":%d", ps.Line)
}

func main() {
	tags := flag.String("tags", "", "build tags")
	tests := flag.Bool("tests", false, "include tests")
	gate := flag.Bool("gate", false, "CI mode: print only violations (explicit String/MarshalText/MarshalJSON on uint256.Int in non-test code, changed allowlisted producers) and exit 1 if any")
	updateProd := flag.Bool("update-producers", false, "rewrite producers.lock after re-reviewing the allowlisted producers")
	flag.Parse()
	root := flag.Arg(0)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	toolDir := filepath.Join(root, "tools", "uint256sweep")
	if *updateProd || *gate {
		v := checkProducers(root, filepath.Join(toolDir, "producers.txt"), filepath.Join(toolDir, "producers.lock"), *updateProd)
		if *updateProd {
			if len(v) > 0 {
				fmt.Fprintln(os.Stderr, strings.Join(v, "\n"))
				os.Exit(1)
			}
			fmt.Fprintln(os.Stderr, "producers.lock updated")
			return
		}
		prodViolations = v
	}
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir:   root,
		Tests: *tests,
	}
	if *tags != "" {
		cfg.BuildFlags = []string{"-tags", *tags}
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		panic(err)
	}
	fset = token.NewFileSet()
	var all []*packages.Package
	seenPkg := map[string]bool{}
	nerr := 0
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if seenPkg[p.ID] || !strings.HasPrefix(p.PkgPath, "github.com/n42blockchain/N42") {
			return
		}
		seenPkg[p.ID] = true
		nerr += len(p.Errors)
		for _, e := range p.Errors {
			fmt.Fprintln(os.Stderr, "pkgerr:", e)
		}
		if p.Fset != nil {
			fset = p.Fset
		}
		all = append(all, p)
	})
	fmt.Fprintf(os.Stderr, "loaded %d N42 packages, %d errors\n", len(all), nerr)

	// pass 1: find types whose MarshalJSON calls hexutil.MarshalJSONHexU256
	for _, p := range all {
		for _, f := range p.Syntax {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv == nil || fd.Name.Name != "MarshalJSON" || fd.Body == nil {
					continue
				}
				uses := false
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok && strings.HasSuffix(calleeName(p.TypesInfo, c), "hexutil.MarshalJSONHexU256") {
						uses = true
					}
					return true
				})
				if uses {
					obj := p.TypesInfo.Defs[fd.Name].(*types.Func)
					recv := obj.Type().(*types.Signature).Recv().Type()
					if pt, ok := recv.(*types.Pointer); ok {
						recv = pt.Elem()
					}
					hexEncTypes[recv.(*types.Named).Obj()] = true
				}
			}
		}
	}
	fmt.Fprintf(os.Stderr, "hex-encoded types: %d\n", len(hexEncTypes))
	for _, p := range all {
		for id, obj := range p.TypesInfo.Defs {
			tn, ok := obj.(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			st, ok := tn.Type().Underlying().(*types.Struct)
			if !ok {
				continue
			}
			for i := 0; i < st.NumFields(); i++ {
				f := st.Field(i)
				if !f.Embedded() {
					continue
				}
				ft := types.Unalias(f.Type())
				if pt, ok := ft.(*types.Pointer); ok {
					ft = types.Unalias(pt.Elem())
				}
				if n, ok := ft.(*types.Named); ok && (hexEncTypes[n.Obj()] || isU256(n)) {
					report("EMBED", relpos(id.Pos(), root), fmt.Sprintf("%s embeds %s", tn.Name(), f.Type()))
				}
			}
		}
	}

	for _, p := range all {
		info := p.TypesInfo
		for _, f := range p.Syntax {
			fname := fset.Position(f.Pos()).Filename
			if strings.Contains(fname, "/.cache/") || strings.Contains(fname, "go-build") {
				continue
			}
			isTest := strings.HasSuffix(fname, "_test.go")
			tagT := ""
			if isTest {
				tagT = "[test]"
			}
			// conversion check helper
			check := func(e ast.Expr, target types.Type, ctx string) {
				if e == nil || target == nil || !isIface(target) {
					return
				}
				tv, ok := info.Types[e]
				if !ok || tv.Type == nil || isIface(tv.Type) {
					return
				}
				any := paths(tv.Type, false)
				if len(any) == 0 {
					return
				}
				js := paths(tv.Type, true)
				kind := "IFACE"
				if len(js) > 0 {
					kind = "IFACE-JSONRAW"
				}
				report(kind+tagT, relpos(e.Pos(), root), fmt.Sprintf("%s | type %s | anyPaths %v | jsonRawPaths %v | expr %s", ctx, tv.Type, any, js, types.ExprString(e)))
			}
			var funcStack []*types.Signature
			var visit func(n ast.Node) bool
			visit = func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncDecl:
					if obj, ok := info.Defs[x.Name].(*types.Func); ok && x.Body != nil {
						funcStack = append(funcStack, obj.Type().(*types.Signature))
						ast.Inspect(x.Body, visit)
						funcStack = funcStack[:len(funcStack)-1]
					}
					return false
				case *ast.FuncLit:
					if sig, ok := info.Types[x].Type.(*types.Signature); ok {
						funcStack = append(funcStack, sig)
						ast.Inspect(x.Body, visit)
						funcStack = funcStack[:len(funcStack)-1]
					}
					return false
				case *ast.SelectorExpr:
					sel := info.Selections[x]
					if sel != nil && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
						fn := sel.Obj().(*types.Func)
						if fn.Pkg() != nil && fn.Pkg().Path() == u256Pkg {
							if changedMethods[fn.Name()] {
								report("METHOD"+tagT, relpos(x.Sel.Pos(), root), fmt.Sprintf("%s on %s | expr %s", fn.Name(), sel.Recv(), types.ExprString(x)))
							}
							if arithMethods[fn.Name()] {
								if arith[fn.Name()] == nil {
									arith[fn.Name()] = map[string]int{}
								}
								arith[fn.Name()][p.PkgPath+tagT]++
								arithLoc[fn.Name()] = append(arithLoc[fn.Name()], relpos(x.Sel.Pos(), root)+tagT)
							}
						}
					}
					if x2, ok := info.Uses[x.Sel].(*types.Func); ok && x2.Pkg() != nil && x2.Pkg().Path() == u256Pkg && x2.Type().(*types.Signature).Recv() == nil {
						name := x2.Name()
						if arithMethods[name] || changedMethods[name] {
							if arith["pkgfn."+name] == nil {
								arith["pkgfn."+name] = map[string]int{}
							}
							arith["pkgfn."+name][p.PkgPath+tagT]++
							arithLoc["pkgfn."+name] = append(arithLoc["pkgfn."+name], relpos(x.Sel.Pos(), root)+tagT)
						}
					}
				case *ast.CallExpr:
					tv := info.Types[x.Fun]
					if tv.IsType() {
						if len(x.Args) == 1 {
							check(x.Args[0], tv.Type, "explicit conversion to "+tv.Type.String())
						}
						return true
					}
					// generic instantiation with u256-containing type args
					fun := ast.Unparen(x.Fun)
					var id *ast.Ident
					switch ff := fun.(type) {
					case *ast.Ident:
						id = ff
					case *ast.SelectorExpr:
						id = ff.Sel
					case *ast.IndexExpr:
						if s, ok := ff.X.(*ast.SelectorExpr); ok {
							id = s.Sel
						} else if i, ok := ff.X.(*ast.Ident); ok {
							id = i
						}
					}
					if id != nil {
						if inst, ok := info.Instances[id]; ok {
							for i := 0; i < inst.TypeArgs.Len(); i++ {
								ta := inst.TypeArgs.At(i)
								if ps := paths(ta, false); len(ps) > 0 {
									report("GENERIC"+tagT, relpos(x.Pos(), root), fmt.Sprintf("callee %s typearg %s paths %v jsonRaw %v", calleeName(info, x), ta, ps, paths(ta, true)))
								}
							}
						}
					}
					sig, ok := tv.Type.(*types.Signature)
					if !ok {
						return true
					}
					cn := calleeName(info, x)
					params := sig.Params()
					for i, a := range x.Args {
						var pt types.Type
						if sig.Variadic() && i >= params.Len()-1 {
							last := params.At(params.Len() - 1).Type()
							if x.Ellipsis.IsValid() {
								pt = last
							} else {
								pt = last.(*types.Slice).Elem()
							}
						} else if i < params.Len() {
							pt = params.At(i).Type()
						}
						check(a, pt, "arg of "+cn)
					}
				case *ast.ReturnStmt:
					if len(funcStack) > 0 {
						res := funcStack[len(funcStack)-1].Results()
						if len(x.Results) == res.Len() {
							for i, r := range x.Results {
								check(r, res.At(i).Type(), "return")
							}
						}
					}
				case *ast.AssignStmt:
					if len(x.Lhs) == len(x.Rhs) {
						for i := range x.Lhs {
							if lt, ok := info.Types[x.Lhs[i]]; ok {
								check(x.Rhs[i], lt.Type, "assign to "+types.ExprString(x.Lhs[i]))
							}
						}
					}
				case *ast.ValueSpec:
					if x.Type != nil {
						t := info.Types[x.Type].Type
						for _, v := range x.Values {
							check(v, t, "var decl")
						}
					}
				case *ast.SendStmt:
					if ct, ok := info.Types[x.Chan].Type.Underlying().(*types.Chan); ok {
						check(x.Value, ct.Elem(), "chan send")
					}
				case *ast.CompositeLit:
					t := info.Types[x].Type
					if t == nil {
						return true
					}
					if st, ok := t.Underlying().(*types.Struct); ok {
						for _, el := range x.Elts {
							kv, ok := el.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							k, ok := kv.Key.(*ast.Ident)
							if !ok || k.Name != "Service" {
								continue
							}
							_ = st
							svcT := info.Types[kv.Value].Type
							if svcT == nil {
								continue
							}
							ms := types.NewMethodSet(svcT)
							if _, isPtr := svcT.(*types.Pointer); !isPtr {
								ms = types.NewMethodSet(types.NewPointer(svcT))
							}
							report("RPCSVC"+tagT, relpos(kv.Pos(), root), fmt.Sprintf("service %s methods %d", svcT, ms.Len()))
							for i := 0; i < ms.Len(); i++ {
								m := ms.At(i).Obj().(*types.Func)
								if !m.Exported() {
									continue
								}
								sig := m.Type().(*types.Signature)
								for j := 0; j < sig.Params().Len(); j++ {
									if ps := paths(sig.Params().At(j).Type(), false); len(ps) > 0 {
										report("RPCPARAM"+tagT, relpos(kv.Pos(), root), fmt.Sprintf("%s.%s param %d %s paths %v", svcT, m.Name(), j, sig.Params().At(j).Type(), ps))
									}
								}
								for j := 0; j < sig.Results().Len(); j++ {
									rt := sig.Results().At(j).Type()
									if isIface(rt) {
										if rt.String() != "error" {
											report("RPCOPAQUE"+tagT, relpos(kv.Pos(), root), fmt.Sprintf("%s.%s returns %s", svcT, m.Name(), rt))
										}
										continue
									}
									if ps := paths(rt, true); len(ps) > 0 {
										report("RPCRAW"+tagT, relpos(kv.Pos(), root), fmt.Sprintf("%s.%s result %s paths %v", svcT, m.Name(), rt, ps))
									}
									if ps := paths(rt, false); len(ps) > 0 {
										report("RPCANY"+tagT, relpos(kv.Pos(), root), fmt.Sprintf("%s.%s result %s paths %v", svcT, m.Name(), rt, ps))
									}
								}
							}
						}
					}
					switch u := t.Underlying().(type) {
					case *types.Struct:
						for i, el := range x.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								if k, ok := kv.Key.(*ast.Ident); ok {
									for j := 0; j < u.NumFields(); j++ {
										if u.Field(j).Name() == k.Name {
											check(kv.Value, u.Field(j).Type(), "field "+t.String()+"."+k.Name)
										}
									}
								}
							} else if i < u.NumFields() {
								check(el, u.Field(i).Type(), "field "+t.String()+"."+u.Field(i).Name())
							}
						}
					case *types.Slice, *types.Array:
						var et types.Type
						if s, ok := u.(*types.Slice); ok {
							et = s.Elem()
						} else {
							et = u.(*types.Array).Elem()
						}
						for _, el := range x.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								el = kv.Value
							}
							check(el, et, "elem of "+t.String())
						}
					case *types.Map:
						for _, el := range x.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								check(kv.Key, u.Key(), "map key of "+t.String())
								check(kv.Value, u.Elem(), "map value of "+t.String()+" key "+types.ExprString(kv.Key))
							}
						}
					}
				}
				return true
			}
			ast.Inspect(f, visit)
		}
	}
	if *gate {
		bad := append([]string(nil), prodViolations...)
		for _, l := range out {
			if strings.HasPrefix(l, "METHOD\t") && !strings.HasPrefix(l, "METHOD[test]") {
				f := strings.SplitN(l, "\t", 3)
				name := strings.Fields(f[2])[0]
				if name == "String" || name == "MarshalText" || name == "MarshalJSON" {
					bad = append(bad, "UINT256-"+strings.ToUpper(name)+" "+f[1]+": "+f[2]+" (decimal since v1.3; use .Hex()/.Dec() or hexutil.U256)")
				}
			}
		}
		if len(bad) > 0 {
			sort.Strings(bad)
			fmt.Println(strings.Join(bad, "\n"))
			fmt.Printf("uint256-sweep: %d violation(s), see docs/UINT256_UPGRADE.md\n", len(bad))
			os.Exit(1)
		}
		fmt.Println("uint256-sweep: clean (0 findings)")
		return
	}
	sort.Strings(out)
	for _, l := range out {
		fmt.Println(l)
	}
	fmt.Println("==== uint256 method/function usage (task 3) ====")
	var names []string
	for k := range arith {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		var ps []string
		for p, c := range arith[k] {
			ps = append(ps, fmt.Sprintf("%s=%d", strings.TrimPrefix(p, "github.com/n42blockchain/N42/"), c))
		}
		sort.Strings(ps)
		fmt.Printf("USE\t%s\t%s\n", k, strings.Join(ps, " "))
	}
	for _, k := range names {
		locs := arithLoc[k]
		sort.Strings(locs)
		fmt.Printf("LOC\t%s\t%s\n", k, strings.Join(locs, " "))
	}
}
