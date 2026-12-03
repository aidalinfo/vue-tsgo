package vue_codegen

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/NikhilVerma/vue-tsgo/internal/collections"
	"github.com/NikhilVerma/vue-tsgo/internal/utils"
	"github.com/NikhilVerma/vue-tsgo/internal/vue/ast"
	"github.com/NikhilVerma/vue-tsgo/internal/vue/diagnostics"
	"github.com/NikhilVerma/vue-tsgo/internal/vue/parser"
	"github.com/microsoft/typescript-go/shim/ast"
	"github.com/microsoft/typescript-go/shim/core"
)

var commentDirectiveRe = regexp.MustCompile(`^\s*@vue-([-a-z]+)(.*)$`)

// jsGlobals is the set of JavaScript global identifiers that Vue allows in template
// expressions without prefixing with the component context.
// Matches Vue core's globalsAllowList: https://github.com/vuejs/core/blob/main/packages/shared/src/globalsAllowList.ts
var jsGlobals = collections.NewSetFromItems(
	"Infinity", "undefined", "NaN",
	"isFinite", "isNaN", "parseFloat", "parseInt",
	"decodeURI", "decodeURIComponent", "encodeURI", "encodeURIComponent",
	"Math", "Number", "Date", "Array", "Object", "Boolean", "String",
	"RegExp", "Map", "Set", "JSON", "Intl", "BigInt",
	"console", "Error", "Symbol",
	"globalThis",
)

type templateCodegenCtx struct {
	*codegenCtx
	scopes                      []collections.Set[string]
	parentComponentVar          string
	condChain                   conditionalChain
	blockConditions             []string // stack of condition expressions for compound event guards
	blockConditionsChainSaveLen int      // saved blockConditions length at start of current v-if chain

	ignoreError    bool
	expectError    bool
	expectErrorLoc core.TextRange

	// Track identifiers accessed via __VLS_ctx for // @ts-ignore [var,...]; blocks.
	// Volar uses a global componentAccessMap with scope-based drain:
	// - Keys are ordered by first insertion
	// - Each key maps to a count of accesses since last drain
	// - When any scope ends, ALL keys with count > 0 are emitted and counts reset
	// - Keys remain in the map (preserving insertion order for future drains)
	accessMapKeys   []string       // ordered unique keys
	accessMapCounts map[string]int // count of accesses since last drain
	// allAccessedVars tracks ALL vars ever accessed via __VLS_ctx (never cleared),
	// used for filtering __VLS_SetupExposed to only include template-used bindings.
	allAccessedVars []string
	// scopeDepth tracks nested scope count for scope drain behavior
	usedVarScopeDepth int
	// skipUsedVarTracking suppresses trackUsedVar calls (e.g., during constructor prop generation)
	skipUsedVarTracking bool
	// Track slot prop variables for slot type generation
	slotProps []slotPropInfo
	// Track root element tags for __VLS_RootEl type (only for single-root detection)
	rootElementTags []string
	// Number of non-comment root children in template
	rootChildCount int
	depth          int
}

type slotPropInfo struct {
	name     string // static slot name (used when nameVar == "")
	propsVar string // variable name for slot props
	nameVar  string // for a dynamic <slot :name="expr">: var holding __VLS_tryAsConstant(expr)
}

func newTemplateCodegenCtx(base *codegenCtx) templateCodegenCtx {
	return templateCodegenCtx{
		codegenCtx: base,
	}
}

func generateTemplate(base *codegenCtx, el *vue_ast.ElementNode) {
	c := newTemplateCodegenCtx(base)
	// Push a top-level scope for tracking used vars
	c.usedVarScopeDepth = 1

	// CSS v-bind(): emit each bound expression (with __VLS_ctx. prefixing) so its
	// referenced variables are type-checked and tracked as used. Volar wraps this
	// region with `// CSS variable injection` markers when the SFC has a <style scoped>.
	if c.hasScopedStyle {
		c.serviceText.WriteString("// CSS variable injection \n")
	}
	for _, vbind := range c.cssVBinds {
		c.serviceText.WriteString("( ")
		c.mapExpressionInNonBindingPositionTrimmed(vbind)
		c.serviceText.WriteString(" );\n")
	}
	if c.hasScopedStyle {
		c.serviceText.WriteString("// CSS variable injection end \n")
	}
	if el != nil {
		// Count non-comment, non-whitespace root children for single-root detection
		for _, child := range el.Children {
			switch child.Kind {
			case vue_ast.KindComment:
				// Skip comments
			case vue_ast.KindText:
				if strings.TrimSpace(child.AsText().Content) != "" {
					c.rootChildCount++
				}
			default:
				c.rootChildCount++
			}
		}
		// Visit children directly, skip <template> wrapper
		for _, child := range el.Children {
			c.visit(child)
		}
		// If root children ended with an unterminated conditional chain, restore blockConditions
		if c.condChain == conditionalChainValid {
			c.blockConditions = c.blockConditions[:c.blockConditionsChainSaveLen]
		}
	}
	// Deferred scoped-class assertions (Volar emits these at the end of the template
	// body, after component ctx vars and before the __VLS_Slots block).
	for _, className := range c.scopedClasses {
		c.serviceText.WriteString("/** @type {__VLS_StyleScopedClasses['")
		c.serviceText.WriteString(className)
		c.serviceText.WriteString("']} */;\n")
	}
	// Volar 2.2.x always emits __VLS_Slots, __VLS_InheritedAttrs, __VLS_TemplateRefs,
	// __VLS_RootEl and __VLS_dollars at the end of the template body (even when empty).
	// Slots
	if len(c.slotProps) > 0 {
		c.templateHasSlots = true
		c.generateSlotTypes()
	} else {
		c.serviceText.WriteString("type __VLS_Slots = {};\n")
	}
	// InheritedAttrs (golar has no fallthrough-attrs inference yet → always {})
	c.serviceText.WriteString("type __VLS_InheritedAttrs = {};\n")
	// TemplateRefs — single object literal: `{ <name>: __VLS_NativeElements['tag'], }`.
	c.serviceText.WriteString("type __VLS_TemplateRefs = {\n")
	for _, ref := range c.templateRefs {
		c.serviceText.WriteString(ref.name)
		c.serviceText.WriteString(": __VLS_NativeElements['")
		c.serviceText.WriteString(ref.elemTag)
		c.serviceText.WriteString("'],\n")
	}
	c.serviceText.WriteString("};\n")
	// RootEl — single root: union of the root element tag(s); otherwise any.
	if len(c.rootElementTags) > 0 && c.rootChildCount == 1 {
		c.serviceText.WriteString("type __VLS_RootEl = \n")
		for _, tag := range c.rootElementTags {
			c.serviceText.WriteString("| __VLS_NativeElements['")
			c.serviceText.WriteString(tag)
			c.serviceText.WriteString("'];\n")
		}
	} else {
		c.serviceText.WriteString("type __VLS_RootEl = any;\n")
	}
	// $slots/$attrs/$refs/$el isolated on __VLS_dollars; CPI→unknown ONLY here.
	c.serviceText.WriteString("var __VLS_dollars!: {\n")
	c.serviceText.WriteString("$slots: __VLS_Slots;\n")
	c.serviceText.WriteString("$attrs: import('vue').ComponentPublicInstance['$attrs'] & Partial<__VLS_InheritedAttrs>;\n")
	c.serviceText.WriteString("$refs: __VLS_TemplateRefs;\n")
	c.serviceText.WriteString("$el: __VLS_RootEl;\n")
	c.serviceText.WriteString("} & { [K in keyof import('vue').ComponentPublicInstance]: unknown };\n")
	// Collect remaining used vars from top-level scope (keys with count > 0)
	for _, key := range c.accessMapKeys {
		count := c.accessMapCounts[key]
		for range count {
			c.usedTemplateVars = append(c.usedTemplateVars, key)
		}
	}
	// Propagate allAccessedVars to codegenCtx
	c.codegenCtx.allAccessedVars = append(c.codegenCtx.allAccessedVars, c.allAccessedVars...)
}

func (c *templateCodegenCtx) enterScope() {
	c.scopes = append(c.scopes, collections.Set[string]{})
}
func (c *templateCodegenCtx) exitScope() {
	if len(c.scopes) > 0 {
		c.scopes = c.scopes[:len(c.scopes)-1]
	}
}
func (c *templateCodegenCtx) declareScopeVar(name string) {
	if len(c.scopes) > 0 {
		c.scopes[len(c.scopes)-1].Add(name)
	}
}

func (c *templateCodegenCtx) trackUsedVar(name string) {
	if c.skipUsedVarTracking {
		return
	}
	// Track in the ordered access map.
	// If this key is new, add it to the key order list.
	if c.accessMapCounts == nil {
		c.accessMapCounts = make(map[string]int)
	}
	if _, exists := c.accessMapCounts[name]; !exists {
		c.accessMapKeys = append(c.accessMapKeys, name)
	}
	c.accessMapCounts[name]++
	// Also track in the never-cleared list for SetupExposed filtering
	c.allAccessedVars = append(c.allAccessedVars, name)
}

func (c *templateCodegenCtx) pushUsedVarScope() {
	c.usedVarScopeDepth++
}

// drainUsedVarScope resets per-scope access counts. Volar 2.2.x accesses template
// vars through __VLS_ctx.<name> directly and does NOT emit the legacy
// `// @ts-ignore [var,...];` drain block, so this no longer emits anything — it only
// keeps the scope-depth bookkeeping and clears counts (allAccessedVars, used to
// filter the __VLS_self setup() return, is tracked separately in trackUsedVar).
func (c *templateCodegenCtx) drainUsedVarScope() {
	c.usedVarScopeDepth--
	for _, key := range c.accessMapKeys {
		c.accessMapCounts[key] = 0
	}
}

func (c *templateCodegenCtx) shouldPrefixIdentifier(identifier *ast.Node) bool {
	name := identifier.Text()

	if jsGlobals.Has(name) {
		return false
	}

	// defineProps result var (e.g. `props`) is accessed bare, not via __VLS_ctx.
	if c.noCtxPrefix.Has(name) {
		return false
	}

	for location := identifier; location != nil; location = location.Parent {
		locals := location.Locals()
		if _, ok := locals[name]; ok {
			return false
		}
	}

	for _, scope := range c.scopes {
		if scope.Has(name) {
			return false
		}
	}

	return true
}

type conditionalChain uint8

const (
	conditionalChainNone conditionalChain = iota
	conditionalChainValid
	conditionalChainBroken
)

func (c *templateCodegenCtx) visit(el *vue_ast.Node) {
	switch el.Kind {
	case vue_ast.KindComment:
		if c.expectError {
			c.mapExpectErrorDirective(c.expectErrorLoc.Pos(), c.expectErrorLoc.End(), 0, 0)
		}
		c.ignoreError = false
		c.expectError = false
		comm := el.AsComment()
		m := commentDirectiveRe.FindStringSubmatch(comm.Content)
		if m == nil {
			return
		}
		switch m[1] {
		case "ignore":
			c.ignoreError = true
		case "expect-error":
			c.expectError = true
			c.expectErrorLoc = comm.Loc
		}
		return
	case vue_ast.KindText:
		text := el.AsText()
		if strings.TrimSpace(text.Content) == "" {
			return
		}
		if c.expectError {
			c.mapExpectErrorDirective(c.expectErrorLoc.Pos(), c.expectErrorLoc.End(), 0, 0)
		}
	case vue_ast.KindElement:
		elementServiceTextStart := c.serviceText.Len()
		elem := el.AsElement()

		var conditionalDirective *vue_ast.DirectiveNode
		var forDirective *vue_ast.ForParseResult
		var slotDirective *vue_ast.DirectiveNode
		var seenProps collections.Set[string]
		hasSeenConditionalDirective := false
		prevCondChain := c.condChain

		// TODO: unexpected props and directives, for example on <template>
		for _, p := range elem.Props {
			if p.Kind != vue_ast.KindDirective {
				attr := p.AsAttribute()
				if seenProps.Has(attr.Name) {
					c.reportDiagnostic(attr.NameLoc, vue_diagnostics.Elements_cannot_have_multiple_X_0_with_the_same_name, "attributes")
				} else {
					seenProps.Add(attr.Name)
				}
				continue
			}
			dir := p.AsDirective()
			if seenProps.Has(dir.RawName) {
				c.reportDiagnostic(dir.NameLoc, vue_diagnostics.Elements_cannot_have_multiple_X_0_with_the_same_name, "directives")
				continue
			} else {
				seenProps.Add(dir.RawName)
			}
			switch dir.Name {
			case "if":
				if hasSeenConditionalDirective {
					c.reportDiagnostic(dir.NameLoc, vue_diagnostics.Multiple_conditional_directives_cannot_coexist_on_the_same_element)
					break
				}
				hasSeenConditionalDirective = true
				c.condChain = conditionalChainValid
				conditionalDirective = dir
			case "else-if":
				if hasSeenConditionalDirective {
					c.reportDiagnostic(dir.NameLoc, vue_diagnostics.Multiple_conditional_directives_cannot_coexist_on_the_same_element)
					break
				}
				hasSeenConditionalDirective = true
				switch c.condChain {
				case conditionalChainNone:
					c.reportDiagnostic(dir.NameLoc, vue_diagnostics.X_0_has_no_adjacent_v_if_or_v_else_if, "v-else-if")
					c.condChain = conditionalChainBroken
				case conditionalChainValid:
					conditionalDirective = dir
				}
			case "else":
				if hasSeenConditionalDirective {
					c.reportDiagnostic(dir.NameLoc, vue_diagnostics.Multiple_conditional_directives_cannot_coexist_on_the_same_element)
					break
				}
				hasSeenConditionalDirective = true
				switch c.condChain {
				case conditionalChainNone:
					c.reportDiagnostic(dir.NameLoc, vue_diagnostics.X_0_has_no_adjacent_v_if_or_v_else_if, "v-else")
				case conditionalChainValid:
					c.condChain = conditionalChainNone
					conditionalDirective = dir
				}
			case "for":
				forDirective = dir.ForParseResult
			// TODO: #slot
			case "slot":
				slotDirective = dir
			}
		}
		// Track blockConditions for condition guards in compound event handlers.
		// Volar saves blockConditions.length at the start of a v-if chain and restores
		// after all branches are processed.
		if conditionalDirective != nil {
			switch conditionalDirective.Name {
			case "else-if":
				// Negate the previous condition for else-if guards
				if len(c.blockConditions) > 0 {
					c.blockConditions[len(c.blockConditions)-1] = "!" + c.blockConditions[len(c.blockConditions)-1]
				}
				c.serviceText.WriteString("else ")
				fallthrough
			case "if":
				if conditionalDirective.Name == "if" {
					// If a previous conditional chain wasn't terminated (no v-else),
					// restore blockConditions before starting a new chain.
					if prevCondChain == conditionalChainValid {
						c.blockConditions = c.blockConditions[:c.blockConditionsChainSaveLen]
					}
					// Save the blockConditions length at chain start
					c.blockConditionsChainSaveLen = len(c.blockConditions)
				}
				c.serviceText.WriteString("if (")
				condStart := c.serviceText.Len()
				if conditionalDirective.Expression != nil && conditionalDirective.Expression.Ast != nil {
					c.mapExpressionInNonBindingPosition(conditionalDirective.Expression)
				} else {
					c.reportDiagnostic(conditionalDirective.Loc, vue_diagnostics.X_0_is_missing_expression, conditionalDirective.RawName)
					c.serviceText.WriteString("1 as number")
				}
				condText := c.serviceText.String()[condStart:]
				c.blockConditions = append(c.blockConditions, "("+condText+")")
				c.serviceText.WriteString(") {\n")
			case "else":
				// Negate the previous condition for else guards
				if len(c.blockConditions) > 0 {
					c.blockConditions[len(c.blockConditions)-1] = "!" + c.blockConditions[len(c.blockConditions)-1]
				}
				c.serviceText.WriteString("else {\n")
			}
		} else if !hasSeenConditionalDirective {
			// A non-conditional element ends any active conditional chain.
			// Restore blockConditions to the saved chain start length.
			if prevCondChain == conditionalChainValid {
				c.blockConditions = c.blockConditions[:c.blockConditionsChainSaveLen]
			}
			c.condChain = conditionalChainNone
		}
		if forDirective != nil {
			c.enterScope()
			c.pushUsedVarScope()
			// Volar uses for...of: for (const [...] of __VLS_vFor((...expr)!)) {
			c.serviceText.WriteString("for (const [")
			if forDirective.Value != nil {
				c.mapExpressionInBindingPosition(forDirective.Value)
			}
			if forDirective.Key != nil {
				c.serviceText.WriteString(",")
				c.mapExpressionInBindingPosition(forDirective.Key)
			}
			if forDirective.Index != nil {
				c.serviceText.WriteString(",")
				c.mapExpressionInBindingPosition(forDirective.Index)
			}
			c.serviceText.WriteString("] of __VLS_getVForSourceType((")
			c.mapExpressionInNonBindingPosition(forDirective.Source)
			c.serviceText.WriteString(")!)) {\n")
		}

		// Handle dynamic <component :is="expr">
		var dynamicComponentExpr *vue_ast.DirectiveNode
		if elem.Tag == "component" {
			// Look for :is directive
			for _, prop := range elem.Props {
				if prop.Kind == vue_ast.KindDirective {
					dir := prop.AsDirective()
					if dir.Name == "bind" && dir.Arg == "is" {
						dynamicComponentExpr = dir
						break
					}
				}
			}
		}

		// TODO: handle template
		isComponent := (elem.Tag == "component" && dynamicComponentExpr != nil) ||
			(elem.Tag != "template" && elem.Tag != "component" && elem.Tag != "slot" && (isBuiltInComponent(elem.Tag) || !isNativeElement(elem.Tag)))
		isTemplate := elem.Tag == "template"
		var ctxVar string
		var componentVar, functionalVar, vnodeVar, ctxVarName, propsVarName, emitsVar, normEmitsVar string
		// compRef is the component expression (componentVar for global/dynamic, the
		// import name for imported); persisted for the deferred ctx-var declaration.
		var compRef string
		var hasEvents, componentHasChildren bool
		_ = functionalVar // may be unused in some paths
		if isNativeElement(elem.Tag) && !isTemplate {
			// Track root elements for __VLS_RootEl type
			if c.depth == 0 {
				c.rootElementTags = append(c.rootElementTags, elem.Tag)
			}
			// Track ref attributes for __VLS_TemplateRefs type
			c.trackRefAttribute(elem)
			c.serviceText.WriteString("__VLS_asFunctionalElement(__VLS_intrinsicElements.")
			c.serviceText.WriteString(elem.Tag)
			c.serviceText.WriteString(", __VLS_intrinsicElements.")
			c.serviceText.WriteString(elem.Tag)
			c.serviceText.WriteString(")({\n")
			propsStart := c.serviceText.Len() - 2
			c.generateElementProps(elem, false)
			propsEnd := c.serviceText.Len() + 1
			c.serviceText.WriteString("});\n")
			// Generate standalone v-model getter for default v-model (no argument)
			c.generateVModelGetter(elem)
			// Ref marker: `/** @type {typeof __VLS_ctx.<ref>} */;` right after the element.
			c.emitRefMarker(elem)
			// Collect scoped CSS classes (assertions are emitted deferred, at the end).
			c.collectScopedClasses(elem)
			// TODO: is this valid?
			tagStart := elem.Loc.Pos() + 1
			c.mapRange(tagStart, tagStart+len(elem.Tag), propsStart, propsEnd)
		} else if isComponent {
			// Volar 2.2.x: for a GLOBAL/DYNAMIC component a componentVar is declared;
			// for an IMPORTED component the import name is used directly (no
			// componentVar). functionalVar, vnodeVar and ctxVar are always allocated
			// (ctxVar's index is reserved even when its `var` decl is skipped).
			tag := elem.Tag
			camelized := camelizeStr(tag)
			capitalized := capitalizeStr(camelized)
			matchedConst := ""
			if dynamicComponentExpr == nil {
				for _, name := range []string{capitalized, camelized, tag} {
					if c.setupBindings.Has(name) {
						matchedConst = name
						break
					}
				}
			}
			isImported := dynamicComponentExpr == nil && matchedConst != ""

			// compRef: expression passed to __VLS_asFunctionalComponent + `new`.
			// typeRef: `typeof …` used in the /** @type */ marker.
			var typeRef string
			if dynamicComponentExpr != nil {
				componentVar = c.newInternalVariable()
				c.serviceText.WriteString("const ")
				c.serviceText.WriteString(componentVar)
				c.serviceText.WriteString(" = ((")
				c.mapExpressionInNonBindingPosition(dynamicComponentExpr.Expression)
				c.serviceText.WriteString("));\n")
				compRef = componentVar
				typeRef = "typeof " + componentVar
			} else if isImported {
				compRef = matchedConst
				typeRef = "typeof " + matchedConst
				// The imported component name is a used binding → returned by setup().
				c.allAccessedVars = append(c.allAccessedVars, matchedConst)
			} else {
				// Global component: const __VLS_0 = ({} as __VLS_WithComponent<...>).Tag;
				componentVar = c.newInternalVariable()
				c.serviceText.WriteString("const ")
				c.serviceText.WriteString(componentVar)
				c.serviceText.WriteString(" = ({} as __VLS_WithComponent<'")
				c.serviceText.WriteString(tag)
				c.serviceText.WriteString("', __VLS_LocalComponents, void, '")
				c.serviceText.WriteString(capitalized)
				c.serviceText.WriteString("', '")
				c.serviceText.WriteString(camelized)
				c.serviceText.WriteString("', '")
				c.serviceText.WriteString(tag)
				c.serviceText.WriteString("'>).")
				c.serviceText.WriteString(tag)
				c.serviceText.WriteString(";\n")
				compRef = componentVar
				typeRef = "typeof __VLS_components." + tag
			}

			// /** @type {[typeRef, (typeRef,) ]} */; — 2 entries unless self-closing.
			// Volar omits this marker for dynamic (<component :is>) components.
			if dynamicComponentExpr == nil {
				c.serviceText.WriteString("/** @type {[")
				c.serviceText.WriteString(typeRef)
				c.serviceText.WriteString(", ")
				if !elem.IsSelfClosing {
					c.serviceText.WriteString(typeRef)
					c.serviceText.WriteString(", ")
				}
				c.serviceText.WriteString("]} */;\n")
			}

			functionalVar = c.newInternalVariable()
			c.serviceText.WriteString("// @ts-ignore\nconst ")
			c.serviceText.WriteString(functionalVar)
			c.serviceText.WriteString(" = __VLS_asFunctionalComponent(")
			c.serviceText.WriteString(compRef)
			c.serviceText.WriteString(", new ")
			c.serviceText.WriteString(compRef)
			c.serviceText.WriteString("({\n")
			// Skip used var tracking for constructor props (Volar generates propCodes once, yields twice)
			c.skipUsedVarTracking = true
			// The `new Comp({...})` props are inference-only (they drive K in
			// __VLS_asFunctionalComponent); the real prop/handler validation is
			// the __VLS_N({...}) call below. Volar marks this region
			// non-verification. Without that, function-valued props emit their
			// handler bodies here with implicitly-any params (e.g.
			// `:on-save="(v) => …"` → TS7006) since the constructor param is
			// untyped — a false positive vue-tsc never reports. Suppress
			// diagnostics for exactly this region (the __VLS_N call still
			// validates the props for real).
			ctorPropsStart := c.serviceText.Len()
			c.generateElementPropsFiltered(elem, true, dynamicComponentExpr)
			c.mapIgnoreDirective(ctorPropsStart, c.serviceText.Len())
			c.skipUsedVarTracking = false
			c.serviceText.WriteString("}));\n")

			vnodeVar = c.newInternalVariable()
			c.serviceText.WriteString("const ")
			c.serviceText.WriteString(vnodeVar)
			c.serviceText.WriteString(" = ")
			c.serviceText.WriteString(functionalVar)
			propsStart := c.serviceText.Len() + 1
			c.serviceText.WriteString("({\n")
			c.generateElementPropsFiltered(elem, true, dynamicComponentExpr)
			c.serviceText.WriteString("}, ...__VLS_functionalComponentArgsRest(")
			c.serviceText.WriteString(functionalVar)
			c.serviceText.WriteString("));\n")
			propsEnd := c.serviceText.Len() - 2
			tagStart := elem.Loc.Pos() + 1
			c.mapRange(tagStart, tagStart+len(elem.Tag), propsStart, propsEnd)

			// Reserve the ctx var index (declared deferred, after children).
			ctxVarName = c.newInternalVariable()

			// Process component events (Volar tuple format)
			for _, prop := range elem.Props {
				if prop.Kind != vue_ast.KindDirective {
					continue
				}

				dir := prop.AsDirective()
				// TODO: dynamic event name
				if dir.Name != "on" || !dir.IsStatic {
					continue
				}
				hasEvents = true
				if emitsVar == "" {
					// First event on this component: emit / normalized-emit / props vars.
					emitsVar = c.newInternalVariable()
					c.serviceText.WriteString("let ")
					c.serviceText.WriteString(emitsVar)
					c.serviceText.WriteString("!: typeof ")
					c.serviceText.WriteString(ctxVarName)
					c.serviceText.WriteString(".emit;\n")

					normEmitsVar = c.newInternalVariable()
					c.serviceText.WriteString("let ")
					c.serviceText.WriteString(normEmitsVar)
					c.serviceText.WriteString("!: __VLS_NormalizeEmits<typeof ")
					c.serviceText.WriteString(emitsVar)
					c.serviceText.WriteString(">;\n")

					propsVarName = c.newInternalVariable()
					c.serviceText.WriteString("let ")
					c.serviceText.WriteString(propsVarName)
					c.serviceText.WriteString("!: __VLS_FunctionalComponentProps<typeof ")
					c.serviceText.WriteString(functionalVar)
					c.serviceText.WriteString(", typeof ")
					c.serviceText.WriteString(vnodeVar)
					c.serviceText.WriteString(">;\n")
				}

				// const __VLS_N: __VLS_NormalizeComponentEvent<props, normEmits, 'onX', 'x', 'camelX'> = {
				// onX: (handler)};
				eventVar := c.newInternalVariable()
				c.serviceText.WriteString("const ")
				c.serviceText.WriteString(eventVar)
				c.serviceText.WriteString(": __VLS_NormalizeComponentEvent<typeof ")
				c.serviceText.WriteString(propsVarName)
				c.serviceText.WriteString(", typeof ")
				c.serviceText.WriteString(normEmitsVar)
				c.serviceText.WriteString(", '")
				camelize("on-"+dir.Arg, &c.serviceText)
				c.serviceText.WriteString("', '")
				c.serviceText.WriteString(dir.Arg)
				c.serviceText.WriteString("', '")
				camelize(dir.Arg, &c.serviceText)
				c.serviceText.WriteString("'> = {\n")
				onName := camelizeStr("on-" + dir.Arg)
				if needsQuoting(onName) {
					c.serviceText.WriteString("'")
					c.serviceText.WriteString(onName)
					c.serviceText.WriteString("'")
				} else {
					c.serviceText.WriteString(onName)
				}
				c.serviceText.WriteString(": ")
				c.generateEventExpression(dir)
				c.serviceText.WriteString("};\n")
			}

			// Component with children: reference the default slot (Volar form
			// `<ctx>.slots!.default;`), then descend into children.
			if len(elem.Children) > 0 {
				c.serviceText.WriteString(ctxVarName)
				c.serviceText.WriteString(".slots!.default;\n")
				c.pushUsedVarScope()
				componentHasChildren = true
			}

			ctxVar = ctxVarName
		} else if isTemplate {
			// For <template> elements with directives (v-if, v-for, etc.),
			// we don't emit element function call — just process children
		}

		// Slot directive handling
		if slotDirective != nil {
			parentComponentCtx := ctxVar
			if parentComponentCtx == "" {
				parentComponentCtx = c.parentComponentVar
			}
			if parentComponentCtx == "" {
				c.reportDiagnostic(slotDirective.Loc.WithEnd(slotDirective.Loc.Pos()+len(slotDirective.RawName)), vue_diagnostics.Slot_does_not_belong_to_the_parent_component)
			} else if slotDirective.Expression != nil {
				// Volar 2.2.x: `const { <name>: __VLS_thisSlot } = <ctx>.slots!;`
				// then `const [<bindings>] = __VLS_getSlotParams(__VLS_thisSlot);`.
				// The intermediate var is the fixed name __VLS_thisSlot (no internal
				// index) and getSlotParams takes a single arg (no `!`, no decl). This
				// is what breaks the `row` implicit-any / self-initializer circularity
				// on generic-component slot destructuring.
				c.enterScope()
				c.serviceText.WriteString("{\nconst { ")
				if !slotDirective.IsStatic && slotDirective.Arg != "" {
					// Dynamic slot name (#[expr]="…"): computed-key destructuring so
					// the forwarded slot resolves against the parent's slot map by
					// its runtime name (Volar model). A literal key would miss it,
					// collapsing the scope to `any`.
					c.serviceText.WriteString("[__VLS_tryAsConstant(")
					c.serviceText.WriteString(slotDirective.Arg)
					c.serviceText.WriteString(")]: ")
				} else if slotDirective.Arg == "" {
					c.serviceText.WriteString("default: ")
				} else if needsQuoting(slotDirective.Arg) {
					c.serviceText.WriteByte('\'')
					c.serviceText.WriteString(slotDirective.Arg)
					c.serviceText.WriteString("': ")
				} else {
					c.serviceText.WriteString(slotDirective.Arg)
					c.serviceText.WriteString(": ")
				}
				c.serviceText.WriteString("__VLS_thisSlot } = ")
				c.serviceText.WriteString(parentComponentCtx)
				c.serviceText.WriteString(".slots!;\nconst [")
				c.mapSlotBindingExpression(slotDirective.Expression)
				c.serviceText.WriteString("] = __VLS_getSlotParams(__VLS_thisSlot);\n")
			}
		}

		// Handle <slot> elements for slot type generation
		if elem.Tag == "slot" {
			c.generateSlotPropsCapture(elem)
		}

		currCondChain := c.condChain
		c.condChain = conditionalChainNone
		currParentComponentVar := c.parentComponentVar
		c.parentComponentVar = ctxVar
		if c.ignoreError {
			c.mapIgnoreDirective(elementServiceTextStart, c.serviceText.Len())
		} else if c.expectError {
			c.mapExpectErrorDirective(c.expectErrorLoc.Pos(), c.expectErrorLoc.End(), elementServiceTextStart, c.serviceText.Len())
		}
		c.depth++
		for _, child := range elem.Children {
			c.visit(child)
		}
		c.depth--
		// If children ended with an unterminated conditional chain (v-if without v-else),
		// restore blockConditions now since no subsequent sibling will trigger the restore.
		if c.condChain == conditionalChainValid {
			c.blockConditions = c.blockConditions[:c.blockConditionsChainSaveLen]
		}
		c.parentComponentVar = currParentComponentVar
		c.condChain = currCondChain

		// Deferred component close: drain scope + emit ctx/props vars
		if isComponent {
			if componentHasChildren {
				c.drainUsedVarScope()
			}
			if componentHasChildren || hasEvents {
				// ctx var (deferred), referencing compRef & vnodeVar. The
				// FunctionalComponentProps var for events is declared inline in the
				// event loop, so it is not re-emitted here.
				c.serviceText.WriteString("var ")
				c.serviceText.WriteString(ctxVarName)
				c.serviceText.WriteString("!: __VLS_PickFunctionalComponentCtx<typeof ")
				c.serviceText.WriteString(compRef)
				c.serviceText.WriteString(", typeof ")
				c.serviceText.WriteString(vnodeVar)
				c.serviceText.WriteString(">;\n")
			}
		}

		if slotDirective != nil && slotDirective.Expression != nil {
			c.exitScope()
			c.serviceText.WriteString("}\n")
		}
		if forDirective != nil {
			c.drainUsedVarScope()
			c.exitScope()
			c.serviceText.WriteString("}\n")
		}
		if conditionalDirective != nil {
			c.serviceText.WriteString("}\n")
			// v-else terminates the chain: restore blockConditions
			if conditionalDirective.Name == "else" {
				c.blockConditions = c.blockConditions[:c.blockConditionsChainSaveLen]
			}
		}
	case vue_ast.KindInterpolation:
		interpolation := el.AsInterpolation()
		interpolationServiceTextStart := c.serviceText.Len()
		c.serviceText.WriteString("( ")
		c.mapExpressionInNonBindingPositionTrimmed(interpolation.Content)
		c.serviceText.WriteString(" );\n")
		if c.ignoreError {
			c.mapIgnoreDirective(interpolationServiceTextStart, c.serviceText.Len())
		} else if c.expectError {
			c.mapExpectErrorDirective(c.expectErrorLoc.Pos(), c.expectErrorLoc.End(), interpolationServiceTextStart, c.serviceText.Len())
		}
	}
	c.ignoreError = false
	c.expectError = false
}

// generateSlotPropsCapture generates slot prop variable capture for <slot> elements.
func (c *templateCodegenCtx) generateSlotPropsCapture(elem *vue_ast.ElementNode) {
	slotName := ""
	var dynamicNameExpr *vue_ast.SimpleExpressionNode // <slot :name="expr">
	propsVar := c.newInternalVariable()

	c.serviceText.WriteString("var ")
	c.serviceText.WriteString(propsVar)
	c.serviceText.WriteString(" = {\n")

	for _, prop := range elem.Props {
		switch prop.Kind {
		case vue_ast.KindAttribute:
			attr := prop.AsAttribute()
			if attr.Name == "name" {
				if attr.Value != nil {
					slotName = attr.Value.Content
				}
				continue
			}
			// Static attribute on <slot>
			c.serviceText.WriteString(attr.Name)
			c.serviceText.WriteString(": ")
			if attr.Value != nil {
				c.serviceText.WriteString("\"")
				c.escapeString(attr.Value.Content)
				c.serviceText.WriteString("\"")
			} else {
				c.serviceText.WriteString("true")
			}
			c.serviceText.WriteString(",\n")
		case vue_ast.KindDirective:
			dir := prop.AsDirective()
			if dir.Name != "bind" {
				continue
			}
			switch dir.Arg {
			case "name":
				// Dynamic slot name (<slot :name="expr">): the slot NAME, not a
				// prop. Captured separately below via __VLS_tryAsConstant so
				// __VLS_Slots becomes a mapped type over the forwarded names.
				dynamicNameExpr = dir.Expression
			case "":
				// v-bind="obj" on <slot>: spread the forwarded scope so the slot
				// props type carries it (Volar model). Without this a wrapper that
				// forwards `<slot v-bind="scope"/>` loses the scope's type and
				// consumers get `any` slot params (TS7006/TS7053). Emit the source
				// expression verbatim inside the spread (do not add `?? {}` — the
				// source supplies its own nullish guard when needed).
				c.serviceText.WriteString("...(")
				if dir.Expression != nil {
					c.mapExpressionInNonBindingPosition(dir.Expression)
				}
				c.serviceText.WriteString("),\n")
			default:
				// Camelize the bound slot-prop name (`:initial-name` → initialName)
				// to match Volar; a raw kebab key here is an unquoted object key
				// that parses as subtraction (`initial-name` → number), corrupting
				// the whole slot-props type to `Number` for consumers.
				camelize(dir.Arg, &c.serviceText)
				c.serviceText.WriteString(": (")
				if dir.Expression != nil {
					c.mapExpressionInNonBindingPosition(dir.Expression)
				}
				c.serviceText.WriteString("),\n")
			}
		}
	}
	c.serviceText.WriteString("};\n")

	nameVar := ""
	if dynamicNameExpr != nil {
		nameVar = c.newInternalVariable()
		c.serviceText.WriteString("var ")
		c.serviceText.WriteString(nameVar)
		c.serviceText.WriteString(" = __VLS_tryAsConstant(")
		c.mapExpressionInNonBindingPosition(dynamicNameExpr)
		c.serviceText.WriteString(");\n")
	}

	if slotName == "" && dynamicNameExpr == nil {
		slotName = "default"
	}

	c.slotProps = append(c.slotProps, slotPropInfo{
		name:     slotName,
		propsVar: propsVar,
		nameVar:  nameVar,
	})
}

// generateSlotTypes generates the __VLS_Slots type from collected slot props.
func (c *templateCodegenCtx) generateSlotTypes() {
	// Emit: // @ts-ignore\nvar __VLS_N = __VLS_M, ;
	// Then: type __VLS_Slots = {} & { name?: (props: typeof __VLS_N) => any };
	for i := range c.slotProps {
		if c.slotProps[i].nameVar != "" {
			// Dynamic-name slot: hoist both the name var and the props var out of
			// the (v-for) block scope so the mapped __VLS_Slots type below can
			// reference them.
			nextName := c.newInternalVariable()
			nextProps := c.newInternalVariable()
			c.serviceText.WriteString("// @ts-ignore\nvar ")
			c.serviceText.WriteString(nextName)
			c.serviceText.WriteString(" = ")
			c.serviceText.WriteString(c.slotProps[i].nameVar)
			c.serviceText.WriteString(", ")
			c.serviceText.WriteString(nextProps)
			c.serviceText.WriteString(" = ")
			c.serviceText.WriteString(c.slotProps[i].propsVar)
			c.serviceText.WriteString(", ;\n")
			c.slotProps[i].nameVar = nextName
			c.slotProps[i].propsVar = nextProps
			continue
		}
		nextVar := c.newInternalVariable()
		c.serviceText.WriteString("// @ts-ignore\nvar ")
		c.serviceText.WriteString(nextVar)
		c.serviceText.WriteString(" = ")
		c.serviceText.WriteString(c.slotProps[i].propsVar)
		c.serviceText.WriteString(", ;\n")
		c.slotProps[i].propsVar = nextVar
	}

	// Build the intersection as `{} & {...} & {...};` — a single declaration.
	// A `;` after each member (instead of only at the end) would terminate the
	// type after the first member, making the rest a syntax error (multi-slot).
	c.serviceText.WriteString("type __VLS_Slots = {}")
	for _, sp := range c.slotProps {
		if sp.nameVar != "" {
			// Mapped type over the forwarded (dynamic) slot names.
			c.serviceText.WriteString("\n& { [K in NonNullable<typeof ")
			c.serviceText.WriteString(sp.nameVar)
			c.serviceText.WriteString(">]?: (props: typeof ")
			c.serviceText.WriteString(sp.propsVar)
			c.serviceText.WriteString(") => any }")
			continue
		}
		c.serviceText.WriteString("\n& { ")
		if needsQuoting(sp.name) {
			c.serviceText.WriteString("'")
			c.serviceText.WriteString(sp.name)
			c.serviceText.WriteString("'")
		} else {
			c.serviceText.WriteString(sp.name)
		}
		c.serviceText.WriteString("?: (props: typeof ")
		c.serviceText.WriteString(sp.propsVar)
		c.serviceText.WriteString(") => any }")
	}
	c.serviceText.WriteString(";\n")
}

type expressionMapper struct {
	*templateCodegenCtx
	expr          *vue_ast.SimpleExpressionNode
	innerStart    int
	lastMappedPos int
	typeOnly      bool
}

func newExpressionMapper(c *templateCodegenCtx, expr *vue_ast.SimpleExpressionNode) expressionMapper {
	return expressionMapper{
		templateCodegenCtx: c,
		expr:               expr,
		innerStart:         expr.Loc.Pos() - expr.PrefixLen,
		lastMappedPos:      expr.Loc.Pos(),
	}
}

func (m *expressionMapper) mapTextToNodePos(pos int) {
	pos += m.innerStart
	m.mapText(m.lastMappedPos, pos)
	m.lastMappedPos = pos
}

func (m *expressionMapper) shouldPrefixIdentifier(identifier *ast.Node) bool {
	if m.typeOnly {
		return false
	}
	return m.templateCodegenCtx.shouldPrefixIdentifier(identifier)
}

// mapExpressionInNonBindingPositionTrimmed maps the expression, skipping leading/trailing whitespace.
// Used for interpolations where Volar trims the expression whitespace.
func (c *templateCodegenCtx) mapExpressionInNonBindingPositionTrimmed(expr *vue_ast.SimpleExpressionNode) {
	// Skip leading whitespace
	sourceContent := c.sourceText[expr.Loc.Pos():expr.Loc.End()]
	leadingSpaces := 0
	for _, ch := range sourceContent {
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			leadingSpaces++
		} else {
			break
		}
	}
	trailingSpaces := 0
	for i := len(sourceContent) - 1; i >= leadingSpaces; i-- {
		if sourceContent[i] == ' ' || sourceContent[i] == '\t' || sourceContent[i] == '\n' || sourceContent[i] == '\r' {
			trailingSpaces++
		} else {
			break
		}
	}

	// Create a modified expression mapper that starts past the leading whitespace
	m := newExpressionMapper(c, expr)
	m.lastMappedPos = expr.Loc.Pos() + leadingSpaces

	if len(expr.Ast.Statements.Nodes) > 0 {
		var parenInner *ast.Node
		nonEmptyCount := 0
		for _, stmt := range expr.Ast.Statements.Nodes {
			if ast.IsEmptyStatement(stmt) {
				continue
			}
			nonEmptyCount++
			if nonEmptyCount == 1 && ast.IsExpressionStatement(stmt) {
				inner := stmt.AsExpressionStatement().Expression
				if ast.IsParenthesizedExpression(inner) {
					parenInner = inner.AsParenthesizedExpression().Expression
				}
			}
		}
		if nonEmptyCount == 1 && parenInner != nil {
			m.mapInNonBindingPosition(parenInner)
			// Map up to end minus trailing spaces and suffix
			endPos := expr.Ast.End() - expr.SuffixLen - trailingSpaces
			m.mapTextToNodePos(endPos)
			return
		}

		for _, stmt := range expr.Ast.Statements.Nodes {
			m.mapInNonBindingPosition(stmt)
		}
	}
	endPos := expr.Ast.End() - expr.SuffixLen - trailingSpaces
	m.mapTextToNodePos(endPos)
}

func (c *templateCodegenCtx) mapExpressionInNonBindingPosition(expr *vue_ast.SimpleExpressionNode) {
	m := newExpressionMapper(c, expr)
	if len(expr.Ast.Statements.Nodes) > 0 {
		// Check for single parenthesized expression, possibly preceded by EmptyStatements.
		// Interpolations are wrapped as ";( expr )" which parses as EmptyStatement + ExpressionStatement(ParenthesizedExpression).
		var parenInner *ast.Node
		nonEmptyCount := 0
		for _, stmt := range expr.Ast.Statements.Nodes {
			if ast.IsEmptyStatement(stmt) {
				continue
			}
			nonEmptyCount++
			if nonEmptyCount == 1 && ast.IsExpressionStatement(stmt) {
				inner := stmt.AsExpressionStatement().Expression
				if ast.IsParenthesizedExpression(inner) {
					parenInner = inner.AsParenthesizedExpression().Expression
				}
			}
		}
		if nonEmptyCount == 1 && parenInner != nil {
			m.mapInNonBindingPosition(parenInner)
			goto FinalizeMapping
		}

		for _, stmt := range expr.Ast.Statements.Nodes {
			m.mapInNonBindingPosition(stmt)
		}
	}
FinalizeMapping:
	m.mapTextToNodePos(expr.Ast.End() - expr.SuffixLen)
}
func (c *templateCodegenCtx) mapExpressionInBindingPosition(expr *vue_ast.SimpleExpressionNode) {
	m := newExpressionMapper(c, expr)
	if len(expr.Ast.Statements.Nodes) > 0 {
		firstStmt := expr.Ast.Statements.Nodes[0]
		// TODO: report non-binding cases
		if ast.IsExpressionStatement(firstStmt) {
			expr := firstStmt.AsExpressionStatement().Expression
			if ast.IsArrowFunction(expr) {
				fn := expr.AsArrowFunction()
				if len(fn.Parameters.Nodes) == 1 && ast.IsParameter(fn.Parameters.Nodes[0]) {
					m.mapInBindingPosition(fn.Parameters.Nodes[0].AsParameterDeclaration().Name())
				}
			}
		}
	}
	m.mapTextToNodePos(expr.Ast.End() - expr.SuffixLen)
}

// mapSlotBindingExpression maps a slot expression like `{ item }: { item: Type }`,
// stripping the type annotation from the destructuring output and returning it separately.
// Returns the type annotation text (e.g., `: { item: Type }`) or "" if no type.
func (c *templateCodegenCtx) mapSlotBindingExpression(expr *vue_ast.SimpleExpressionNode) string {
	m := newExpressionMapper(c, expr)
	var typeText string
	if len(expr.Ast.Statements.Nodes) > 0 {
		firstStmt := expr.Ast.Statements.Nodes[0]
		if ast.IsExpressionStatement(firstStmt) {
			arrowExpr := firstStmt.AsExpressionStatement().Expression
			if ast.IsArrowFunction(arrowExpr) {
				fn := arrowExpr.AsArrowFunction()
				if len(fn.Parameters.Nodes) == 1 && ast.IsParameter(fn.Parameters.Nodes[0]) {
					param := fn.Parameters.Nodes[0].AsParameterDeclaration()
					m.mapInBindingPosition(param.Name())
					if param.Type != nil {
						// Map text up to end of binding name, excluding the type annotation
						m.mapTextToNodePos(param.Name().End())
						// Extract the type annotation text from source (": { item: Type }")
						nameEnd := param.Name().End()
						typeEnd := param.Type.End()
						innerStart := expr.Loc.Pos() - expr.PrefixLen
						typeText = c.sourceText[innerStart+nameEnd : innerStart+typeEnd]
						// Skip past the type in the mapper so it's not emitted
						m.lastMappedPos = innerStart + typeEnd
					}
				}
			}
		}
	}
	m.mapTextToNodePos(expr.Ast.End() - expr.SuffixLen)
	return typeText
}

func (m *expressionMapper) mapInBindingPosition(node *ast.BindingName) bool {
	switch node.Kind {
	case ast.KindIdentifier:
		m.declareScopeVar(node.AsIdentifier().Text)
	case ast.KindArrayBindingPattern, ast.KindObjectBindingPattern:
		for _, elem := range node.AsBindingPattern().Elements.Nodes {
			bindingElem := elem.AsBindingElement()
			if visit(m.mapInNonBindingPositionIfNotIdentifier, bindingElem.PropertyName) ||
				visit(m.mapInBindingPosition, bindingElem.Name()) ||
				visit(m.mapInNonBindingPosition, bindingElem.Initializer) {
				return true
			}
		}
	}
	return false
}

func visit(v ast.Visitor, node *ast.Node) bool {
	if node != nil {
		return v(node)
	}
	return false
}
func visitNodeList(v ast.Visitor, nodeList *ast.NodeList) bool {
	if nodeList == nil {
		return false
	}
	return slices.ContainsFunc(nodeList.Nodes, v)
}

func (m *expressionMapper) withTypeOnlyVisit(fn func() bool) bool {
	before := m.typeOnly
	m.typeOnly = true
	res := fn()
	m.typeOnly = before
	return res
}
func (m *expressionMapper) typeOnlyVisit(node *ast.Node) bool {
	return m.withTypeOnlyVisit(func() bool {
		return visit(m.mapInNonBindingPosition, node)
	})
}
func (m *expressionMapper) valueOnlyVisit(node *ast.Node) bool {
	before := m.typeOnly
	m.typeOnly = false
	res := visit(m.mapInNonBindingPosition, node)
	m.typeOnly = before
	return res
}
func (m *expressionMapper) typeOnlyNodeListVisit(nodeList *ast.NodeList) bool {
	if nodeList == nil {
		return false
	}
	return m.withTypeOnlyVisit(func() bool {
		for _, n := range nodeList.Nodes {
			if visit(m.mapInNonBindingPosition, n) {
				return true
			}
		}
		return false
	})
}

func (m *expressionMapper) mapInNonBindingPositionIfNotIdentifier(node *ast.Node) bool {
	return !ast.IsIdentifier(node) && m.mapInNonBindingPosition(node)
}

func (m *expressionMapper) mapInNonBindingPosition(node *ast.Node) bool {
	switch node.Kind {
	case ast.KindIdentifier:
		if m.shouldPrefixIdentifier(node) {
			// TODO: perf
			p := utils.TrimNodeTextRange(m.expr.Ast, node)
			m.mapTextToNodePos(p.Pos())
			m.serviceText.WriteString("__VLS_ctx.")
			m.mapTextToNodePos(p.End())
			// Track this identifier as used
			m.trackUsedVar(node.AsIdentifier().Text)
		}
		return false
	case ast.KindShorthandPropertyAssignment:
		name := node.Name()
		if m.shouldPrefixIdentifier(name) {
			m.mapTextToNodePos(node.Pos())
			m.serviceText.WriteString(name.Text())
			m.serviceText.WriteString(": __VLS_ctx.")
			m.mapTextToNodePos(node.End())
			m.trackUsedVar(name.Text())
		}
		return false
	case ast.KindPropertyAccessExpression:
		n := node.AsPropertyAccessExpression()
		return visit(m.mapInNonBindingPosition, n.Expression) || visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name())
	case ast.KindQualifiedName:
		n := node.AsQualifiedName()
		return visit(m.mapInNonBindingPosition, n.Left) || visit(m.mapInNonBindingPositionIfNotIdentifier, n.Right)
	case ast.KindEnumMember:
		n := node.AsEnumMember()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || visit(m.mapInNonBindingPosition, n.Initializer)
	case ast.KindPropertyDeclaration:
		n := node.AsPropertyDeclaration()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || m.typeOnlyVisit(n.Type) || visit(m.mapInNonBindingPosition, n.Initializer)
	case ast.KindPropertyAssignment:
		n := node.AsPropertyAssignment()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || visit(m.mapInNonBindingPosition, n.Initializer)
	case ast.KindGetAccessor:
		n := node.AsGetAccessorDeclaration()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindSetAccessor:
		n := node.AsSetAccessorDeclaration()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindVariableDeclaration:
		decl := node.AsVariableDeclaration()
		return visit(m.mapInBindingPosition, decl.Name()) || m.typeOnlyVisit(decl.Type) || visit(m.mapInNonBindingPosition, decl.Initializer)
	case ast.KindBreakStatement,
		ast.KindContinueStatement,
		ast.KindLabeledStatement,
		ast.KindModuleDeclaration:
		return false
	case ast.KindFunctionDeclaration:
		n := node.AsFunctionDeclaration()
		return m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindArrowFunction:
		n := node.AsArrowFunction()
		return m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindFunctionExpression:
		n := node.AsFunctionExpression()
		return m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindClassDeclaration:
		n := node.ClassLikeData()
		return m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.HeritageClauses) || visitNodeList(m.mapInNonBindingPosition, n.Members)
	case ast.KindConstructor:
		n := node.AsConstructorDeclaration()
		return m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindMethodDeclaration:
		n := node.AsMethodDeclaration()
		return visit(m.mapInNonBindingPositionIfNotIdentifier, n.Name()) || m.typeOnlyNodeListVisit(n.TypeParameters) || visitNodeList(m.mapInNonBindingPosition, n.Parameters) || m.typeOnlyVisit(n.Type) || m.typeOnlyVisit(n.FullSignature) || visit(m.mapInNonBindingPosition, n.Body)
	case ast.KindHeritageClause:
		n := node.AsHeritageClause()
		if n.Token == ast.KindImplementsKeyword {
			return m.withTypeOnlyVisit(func() bool {
				return node.ForEachChild(m.mapInNonBindingPosition)
			})
		}
	case ast.KindExpressionWithTypeArguments:
		n := node.AsExpressionWithTypeArguments()
		return visit(m.mapInNonBindingPosition, n.Expression) || m.typeOnlyNodeListVisit(n.TypeArguments)
	case ast.KindParameter:
		n := node.AsParameterDeclaration()
		return visit(m.mapInNonBindingPosition, n.Name()) || m.typeOnlyVisit(n.Type) || visit(m.mapInNonBindingPosition, n.Initializer)
	case ast.KindAsExpression:
		n := node.AsAsExpression()
		return visit(m.mapInNonBindingPosition, n.Expression) || m.typeOnlyVisit(n.Type)
	case ast.KindCallExpression:
		n := node.AsCallExpression()
		return visit(m.mapInNonBindingPosition, n.Expression) || m.typeOnlyNodeListVisit(n.TypeArguments) || visitNodeList(m.mapInNonBindingPosition, n.Arguments)
	case ast.KindTypeQuery:
		n := node.AsTypeQueryNode()
		return m.valueOnlyVisit(n.ExprName) || m.typeOnlyNodeListVisit(n.TypeArguments)
	case ast.KindTypeAliasDeclaration, ast.KindInterfaceDeclaration:
		return m.withTypeOnlyVisit(func() bool {
			return node.ForEachChild(m.mapInNonBindingPosition)
		})
	}
	// TODO: JSX

	return node.ForEachChild(m.mapInNonBindingPosition)
}

func camelizeStr(str string) string {
	var buf strings.Builder
	return camelize(str, &buf)
}

func capitalizeStr(str string) string {
	if len(str) == 0 {
		return str
	}
	return strings.ToUpper(str[:1]) + str[1:]
}

func camelize(str string, buf *strings.Builder) string {
	oldLen := buf.Len()
	hadDash := false
	lastWritten := 0
	for i, r := range str {
		if r == '-' {
			hadDash = true
			// TODO: what if double dash, like foo--bar
			continue
		}

		if hadDash {
			hadDash = false
			buf.WriteString(str[lastWritten : i-1])
			// TODO(perf): fast path for ascii, also ToUpper allocates internally
			buf.WriteString(strings.ToUpper(string(r)))
			lastWritten = i + utf8.RuneLen(r)
		}
	}
	buf.WriteString(str[lastWritten:])
	// TODO(perf): double check that this doesn't allocate
	return buf.String()[oldLen:buf.Len()]
}

func isBuiltInComponent(name string) bool {
	switch name {
	case "Teleport",
		"teleport",
		"Suspense",
		"suspense",
		"KeepAlive",
		"keep-alive",
		"BaseTransition",
		"base-transition",
		"Transition",
		"transition",
		"TransitionGroup",
		"transition-group":
		return true
	default:
		return false
	}
}

func isNativeElement(name string) bool {
	_, ok := vue_parser.NativeTags[name]
	return ok
}

func (c *templateCodegenCtx) escapeString(str string) {
	for _, r := range str {
		switch r {
		case '\\':
			c.serviceText.WriteString("\\x5c")
		case '\n':
			c.serviceText.WriteString("\\x0a")
		case '\'':
			c.serviceText.WriteString("\\x27")
		default:
			c.serviceText.WriteRune(r)
		}
	}
}

// getStaticClassName extracts the static class value from an element's attributes.
func getStaticClassName(elem *vue_ast.ElementNode) string {
	for _, prop := range elem.Props {
		if prop.Kind == vue_ast.KindAttribute {
			attr := prop.AsAttribute()
			if attr.Name == "class" && attr.Value != nil {
				return attr.Value.Content
			}
		}
	}
	return ""
}

// emitScopedClassAssertion emits /** @type {__VLS_StyleScopedClasses['class']} */; after an element
// with a class attribute, when a scoped style block exists.
// collectScopedClasses records the static classes of an element (in first-seen
// order). Volar emits the `__VLS_StyleScopedClasses[...]` assertions deferred, at
// the end of the template body (see generateTemplate), not inline per element.
func (c *templateCodegenCtx) collectScopedClasses(elem *vue_ast.ElementNode) {
	classAttr := getStaticClassName(elem)
	if classAttr == "" {
		return
	}
	for _, className := range strings.Fields(classAttr) {
		if c.scopedClassesSet == nil {
			c.scopedClassesSet = map[string]bool{}
		}
		if !c.scopedClassesSet[className] {
			c.scopedClassesSet[className] = true
			c.scopedClasses = append(c.scopedClasses, className)
		}
	}
}

// emitRefMarker emits `/** @type {typeof __VLS_ctx.<ref>} */;` after an element
// carrying a static `ref="..."` attribute.
func (c *templateCodegenCtx) emitRefMarker(elem *vue_ast.ElementNode) {
	for _, prop := range elem.Props {
		if prop.Kind != vue_ast.KindAttribute {
			continue
		}
		attr := prop.AsAttribute()
		if attr.Name == "ref" && attr.Value != nil {
			c.serviceText.WriteString("/** @type {typeof __VLS_ctx.")
			c.serviceText.WriteString(attr.Value.Content)
			c.serviceText.WriteString("} */;\n")
			// The ref target is accessed via __VLS_ctx → returned by setup().
			c.allAccessedVars = append(c.allAccessedVars, attr.Value.Content)
		}
	}
}

// trackRefAttribute tracks ref attributes on elements for __VLS_TemplateRefs type.
func (c *templateCodegenCtx) trackRefAttribute(elem *vue_ast.ElementNode) {
	for _, prop := range elem.Props {
		if prop.Kind == vue_ast.KindAttribute {
			attr := prop.AsAttribute()
			if attr.Name == "ref" && attr.Value != nil {
				c.templateRefs = append(c.templateRefs, templateRefInfo{
					name:    attr.Value.Content,
					elemTag: elem.Tag,
				})
				return
			}
		}
	}
}

func (c *templateCodegenCtx) generateElementProps(elem *vue_ast.ElementNode, isComponent bool) {
	c.generateElementPropsFiltered(elem, isComponent, nil)
}

func (c *templateCodegenCtx) generateElementPropsFiltered(elem *vue_ast.ElementNode, isComponent bool, skipDirective *vue_ast.DirectiveNode) {
	// Volar generates event props first, then other props (two passes).
	for pass := 0; pass < 2; pass++ {
		for _, prop := range elem.Props {
			// Skip the directive if specified (e.g., :is for dynamic components)
			if skipDirective != nil && prop.Kind == vue_ast.KindDirective {
				dir := prop.AsDirective()
				if dir == skipDirective {
					continue
				}
			}

			isEventProp := prop.Kind == vue_ast.KindDirective && prop.AsDirective().Name == "on"
			if pass == 0 && !isEventProp {
				continue // First pass: events only
			}
			if pass == 1 && isEventProp {
				continue // Second pass: non-events only
			}
			c.generateSingleProp(prop, elem, isComponent)
		}
	}
}

// needsQuoting returns true if a prop name contains characters invalid in JS identifiers.
func needsQuoting(name string) bool {
	return strings.ContainsAny(name, "-:")
}

// defaultHTMLAttributes is Volar's default vueCompilerOptions.htmlAttributes:
// attribute names matching these patterns stay as written on components.
var defaultHTMLAttributes = []string{"aria-*"}

// shouldCamelizeComponentProp reports whether a static prop name on a
// component is camelized, following Volar's getShouldCamelize
// (codegen/template/elementProps.ts): only names that are already in
// hyphenated form (no uppercase letter) and match no htmlAttributes pattern.
// `aria-label` is therefore passed as the `'aria-label'` attribute, never as
// the `ariaLabel` prop.
func shouldCamelizeComponentProp(name string) bool {
	if strings.ToLower(name) != name {
		return false
	}
	for _, pattern := range defaultHTMLAttributes {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return false
			}
		} else if name == pattern {
			return false
		}
	}
	return true
}

// writeComponentPropName writes a static component prop name: camelized when
// Volar camelizes it, quoted as written otherwise.
func (c *templateCodegenCtx) writeComponentPropName(name string) {
	if shouldCamelizeComponentProp(name) {
		camelize(name, &c.serviceText)
	} else if needsQuoting(name) {
		c.serviceText.WriteString("'")
		c.serviceText.WriteString(name)
		c.serviceText.WriteString("'")
	} else {
		c.serviceText.WriteString(name)
	}
}

func (c *templateCodegenCtx) generateSingleProp(prop *vue_ast.Node, elem *vue_ast.ElementNode, isComponent bool) {
	switch prop.Kind {
	case vue_ast.KindAttribute:
		attr := prop.AsAttribute()
		// Volar uses spread format for class: ...{ class: "value" }
		if attr.Name == "class" {
			c.serviceText.WriteString("...{ class: ")
			if attr.Value == nil {
				c.serviceText.WriteString("true")
			} else {
				c.serviceText.WriteString("\"")
				c.escapeString(attr.Value.Content)
				c.serviceText.WriteString("\"")
			}
			c.serviceText.WriteString(" },\n")
			return
		}
		if attr.Name == "ref" {
			c.serviceText.WriteString("ref: ")
			if attr.Value == nil {
				c.serviceText.WriteString("true")
			} else {
				c.serviceText.WriteString("\"")
				c.escapeString(attr.Value.Content)
				c.serviceText.WriteString("\"")
			}
			c.serviceText.WriteString(",\n")
			return
		}
		propNameStart := c.serviceText.Len()
		if isComponent {
			// Component props: camelized like Volar (model-value → modelValue,
			// but aria-* stays as written)
			c.writeComponentPropName(attr.Name)
		} else if needsQuoting(attr.Name) {
			c.serviceText.WriteString("'")
			c.serviceText.WriteString(attr.Name)
			c.serviceText.WriteString("'")
		} else {
			camelize(attr.Name, &c.serviceText)
		}
		propNameEnd := c.serviceText.Len()
		c.mapRange(attr.Loc.Pos(), attr.Loc.Pos()+len(attr.Name), propNameStart, propNameEnd)
		c.mapPropName(propNameStart, propNameEnd)
		if attr.Value == nil {
			c.serviceText.WriteString(": true,\n")
		} else {
			c.serviceText.WriteString(": \"")
			c.escapeString(attr.Value.Content)
			c.serviceText.WriteString("\",\n")
		}
	case vue_ast.KindDirective:
		dir := prop.AsDirective()
		if dir.Name == "on" {
			// TODO: dynamic event handling
			if !dir.IsStatic {
				break
			}

			if isComponent {
				// Component events: always quote event name, use {} as any placeholder
				c.serviceText.WriteString("...{ '")
				name := camelizeStr("on-" + dir.Arg)
				c.serviceText.WriteString(name)
				c.serviceText.WriteString("': {} as any },\n")
			} else {
				// Native element events: ...{ onClick: expr },
				c.serviceText.WriteString("...{ ")
				c.generateEventNameBare(dir)
				c.serviceText.WriteString(": ")
				c.generateEventExpression(dir)
				c.serviceText.WriteString("},\n")
			}
			break
		}
		isBind := dir.Name == "bind"
		isModel := dir.Name == "model"
		if !isBind && !isModel {
			break
		}
		// Native-element v-model without arg is emitted as a standalone getter
		// (generateVModelGetter). Components instead get an explicit `modelValue`
		// prop binding here, matching Volar.
		if isModel && dir.Arg == "" && !isComponent {
			break
		}
		if isBind && dir.Arg == "" {
			c.serviceText.WriteString("...(")
			c.mapExpressionInNonBindingPosition(dir.Expression)
			c.serviceText.WriteString("),\n")
			break
		}

		// Volar uses spread for style: ...{ style: (expr) }
		if isBind && dir.Arg == "style" {
			c.serviceText.WriteString("...{ style: (")
			if dir.Expression != nil {
				c.mapExpressionInNonBindingPosition(dir.Expression)
			}
			c.serviceText.WriteString(") },\n")
			break
		}

		propNameStart := c.serviceText.Len()
		if isBind {
			if isComponent {
				// Component props: camelized like Volar (model-value → modelValue,
				// but aria-* stays as written)
				c.writeComponentPropName(dir.Arg)
			} else if needsQuoting(dir.Arg) {
				c.serviceText.WriteString("'")
				c.serviceText.WriteString(dir.Arg)
				c.serviceText.WriteString("'")
			} else {
				camelize(dir.Arg, &c.serviceText)
			}
		} else {
			if (dir.Arg == "" || dir.Arg == "value") && (elem.Tag == "input" || elem.Tag == "textarea" || elem.Tag == "select") {
				c.serviceText.WriteString("value")
			} else if dir.Arg == "" {
				c.serviceText.WriteString("modelValue")
			} else if isComponent {
				// Component v-model: camelize (is-open → isOpen)
				camelize(dir.Arg, &c.serviceText)
			} else {
				c.serviceText.WriteString(dir.Arg)
			}
		}
		propNameEnd := c.serviceText.Len()
		// TODO: more accurate range
		c.mapRange(dir.Loc.Pos(), dir.Loc.End(), propNameStart, propNameEnd)
		c.mapPropName(propNameStart, propNameEnd)

		c.serviceText.WriteString(": (")
		if dir.Expression == nil {
			c.serviceText.WriteString("__VLS_ctx.")
			accessStart := c.serviceText.Len()
			c.serviceText.WriteString(c.serviceText.String()[propNameStart:propNameEnd])
			c.mapRange(dir.Loc.Pos(), dir.Loc.End(), accessStart, c.serviceText.Len())
		} else {
			c.mapExpressionInNonBindingPosition(dir.Expression)
		}
		c.serviceText.WriteString("),\n")

		// Component v-model modifiers are passed as the `<model>Modifiers` prop,
		// e.g. `modelModifiers: { number: true, },` for `v-model.number`. Components
		// that type their model from the modifiers (Nuxt UI's UInput:
		// ApplyModifiers<T, Mod>) otherwise infer the unmodified (string) type.
		// Matches Volar's generateModifiers (template/elementProps.ts).
		if isModel && isComponent && (dir.Arg == "" || dir.IsStatic) && len(dir.Modifiers) > 0 {
			keyStart := c.serviceText.Len()
			if dir.Arg == "" {
				c.serviceText.WriteString("modelModifiers")
			} else {
				camelize(dir.Arg, &c.serviceText)
				c.serviceText.WriteString("Modifiers")
			}
			// The key maps to the `.mod1.mod2` source range (dots included).
			c.mapRange(dir.Modifiers[0].Loc.Pos()-1, dir.Modifiers[len(dir.Modifiers)-1].Loc.End(), keyStart, c.serviceText.Len())
			c.serviceText.WriteString(": { ")
			for _, mod := range dir.Modifiers {
				nameStart := c.serviceText.Len()
				if needsQuoting(mod.Name) {
					c.serviceText.WriteString("'")
					c.serviceText.WriteString(mod.Name)
					c.serviceText.WriteString("'")
				} else {
					c.serviceText.WriteString(mod.Name)
				}
				c.mapRange(mod.Loc.Pos(), mod.Loc.End(), nameStart, c.serviceText.Len())
				c.serviceText.WriteString(": true, ")
			}
			c.serviceText.WriteString("},\n")
		}
	}
}

func (c *templateCodegenCtx) generateEventName(dir *vue_ast.DirectiveNode) {
	emitNameStart := c.serviceText.Len()
	c.serviceText.WriteByte('\'')
	camelize("on-"+dir.Arg, &c.serviceText)
	c.mapRange(dir.Loc.Pos(), dir.Loc.Pos()+len(dir.RawName), emitNameStart, c.serviceText.Len()+1)
	c.serviceText.WriteByte('\'')
}

// generateEventNameBare generates event name for spread format.
// Names with special characters (colons from update:xxx) are quoted.
func (c *templateCodegenCtx) generateEventNameBare(dir *vue_ast.DirectiveNode) {
	emitNameStart := c.serviceText.Len()
	name := camelizeStr("on-" + dir.Arg)
	if needsQuoting(name) {
		c.serviceText.WriteString("'")
		c.serviceText.WriteString(name)
		c.serviceText.WriteString("'")
	} else {
		c.serviceText.WriteString(name)
	}
	_ = emitNameStart
	// TODO: mapping
}

func (c *templateCodegenCtx) generateEventExpression(dir *vue_ast.DirectiveNode) {
	if dir.Expression == nil || dir.Expression.Ast == nil {
		c.serviceText.WriteString("() => {}")
		return
	}
	isCompound := true
	if len(dir.Expression.Ast.Statements.Nodes) == 0 {
		panic("Expected event listener AST to have at least one statement")
	}
	if len(dir.Expression.Ast.Statements.Nodes) == 1 {
		if ast.IsExpressionStatement(dir.Expression.Ast.Statements.Nodes[0]) {
			expr := ast.SkipParentheses(dir.Expression.Ast.Statements.Nodes[0].AsExpressionStatement().Expression)
			if ast.IsArrowFunction(expr) || ast.IsIdentifier(expr) || ast.IsPropertyAccessExpression(expr) || ast.IsFunctionExpression(expr) {
				isCompound = false
			}
		}
	}

	if isCompound {
		c.serviceText.WriteString("(...[$event]) => {\n")
		c.enterScope()
		c.declareScopeVar("$event")
		c.pushUsedVarScope()
		// Emit condition guards for compound event handlers inside v-if/v-else blocks.
		// Volar stores conditions wrapped in parens: (expr). Negation prepends !: !(expr).
		// The guard format is: if (!COND) return; — so for negated conditions it becomes
		// if (!!(expr)) return; and for direct conditions if (!(expr)) return;
		for _, cond := range c.blockConditions {
			c.serviceText.WriteString("if (!")
			c.serviceText.WriteString(cond)
			c.serviceText.WriteString(") return;\n")
		}
		c.mapExpressionInNonBindingPosition(dir.Expression)
		c.serviceText.WriteString(";\n") // endOfLine after compound expression
		c.drainUsedVarScope()
		c.exitScope()
		c.serviceText.WriteString("}")
	} else {
		// Simple expression: wrap in parens like Volar: (expr)
		c.serviceText.WriteString("(")
		c.mapExpressionInNonBindingPosition(dir.Expression)
		c.serviceText.WriteString(")")
	}

}

// generateVModelGetter generates a standalone getter expression for v-model without an argument.
// Volar's pattern for default v-model: element props don't include the binding, instead
// a standalone expression `(__VLS_ctx.value);` is generated after the element.
func (c *templateCodegenCtx) generateVModelGetter(elem *vue_ast.ElementNode) {
	for _, prop := range elem.Props {
		if prop.Kind != vue_ast.KindDirective {
			continue
		}
		dir := prop.AsDirective()
		if dir.Name != "model" {
			continue
		}
		// Only generate standalone getter for v-model without argument (default v-model)
		if dir.Arg != "" {
			continue
		}
		// Generate: (__VLS_ctx.expression);
		c.serviceText.WriteString("(")
		if dir.Expression != nil {
			c.mapExpressionInNonBindingPosition(dir.Expression)
		}
		c.serviceText.WriteString(");\n")
		return // Only one v-model per element
	}
}
