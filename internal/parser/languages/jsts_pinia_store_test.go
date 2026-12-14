package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// piniaPlaceholder returns the store-factory placeholder edge for a given
// store_action, or nil.
func piniaPlaceholder(edges []*graph.Edge, action string) *graph.Edge {
	for _, e := range edges {
		if e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "store-factory" {
			continue
		}
		if sa, _ := e.Meta["store_action"].(string); sa == action {
			return e
		}
	}
	return nil
}

func TestPinia_OptionsStoreInstanceCall(t *testing.T) {
	src := `import { defineStore } from 'pinia';
export const useUserStore = defineStore('user', {
  actions: { login(u) { return u; } },
});
const user = useUserStore();
function go() { user.login('x'); }
`
	res, err := NewTypeScriptExtractor().Extract("store.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	e := piniaPlaceholder(res.Edges, "login")
	if e == nil {
		t.Fatalf("no store-factory placeholder for user.login()")
	}
	if e.From != "store.ts::go" {
		t.Errorf("placeholder From = %q (want store.ts::go)", e.From)
	}
	if sb, _ := e.Meta["store_binding"].(string); sb != "useUserStore" {
		t.Errorf("store_binding = %q (want useUserStore)", sb)
	}
}

func TestPinia_SetupStoreActionsTagged(t *testing.T) {
	src := `import { defineStore } from 'pinia';
export const useUserStore = defineStore('user', () => {
  function login(u) { return u; }
  return { login };
});
const user = useUserStore();
function go() { user.login('x'); }
`
	res, err := NewTypeScriptExtractor().Extract("store.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	// The setup-store action is tagged so it joins the store-factory index.
	var tagged bool
	for _, n := range res.Nodes {
		if n.Name == "login" && n.Meta != nil {
			if sf, _ := n.Meta["store_factory"].(string); sf == "useUserStore" {
				tagged = true
			}
		}
	}
	if !tagged {
		t.Errorf("setup-store login action not tagged with store_factory")
	}
	if piniaPlaceholder(res.Edges, "login") == nil {
		t.Errorf("no store-factory placeholder for setup-store user.login()")
	}
}

func TestPinia_VueSFCScriptSetupCallerScope(t *testing.T) {
	// The .vue <script setup> body must materialise an enclosing function so
	// the placeholder's From is non-empty.
	vue := `<script setup>
import { useUserStore } from '@/stores/user';
const user = useUserStore();
function go() { user.login('x'); }
</script>
<template><button @click="go">go</button></template>
`
	res, err := NewVueExtractor().Extract("Profile.vue", []byte(vue))
	if err != nil {
		t.Fatal(err)
	}
	e := piniaPlaceholder(res.Edges, "login")
	if e == nil {
		t.Fatalf("no store-factory placeholder from a .vue SFC")
	}
	if e.From == "" {
		t.Errorf("placeholder From is empty — the SFC script has no caller scope")
	}
	if sb, _ := e.Meta["store_binding"].(string); sb != "useUserStore" {
		t.Errorf("store_binding = %q (want useUserStore)", sb)
	}
}

func TestPinia_NonStoreGetterIgnored(t *testing.T) {
	// A plain `useThing()` (not a *Store getter) must not produce a
	// store-factory placeholder.
	src := `const t = useThing();
function go() { t.run(); }
`
	res, err := NewTypeScriptExtractor().Extract("x.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if piniaPlaceholder(res.Edges, "run") != nil {
		t.Errorf("non-store getter must not produce a store-factory placeholder")
	}
}

func TestPinia_LetBeforeEachAndAnonymousIt(t *testing.T) {
	src := `import { beforeEach, describe, it } from 'vitest';
import { useAccountStore } from '~/stores/account';

describe('account store', () => {
  let accountStore: ReturnType<typeof useAccountStore>;
  beforeEach(() => {
    accountStore = useAccountStore();
  });
  it('fetches payment list', async () => {
    await accountStore.fetchPaymentList();
  });
});
`
	res, err := NewTypeScriptExtractor().Extract("app/stores/tests/account.spec.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	e := piniaPlaceholder(res.Edges, "fetchPaymentList")
	if e == nil {
		t.Fatalf("expected store-factory placeholder for accountStore.fetchPaymentList()")
	}
	if e.From != "app/stores/tests/account.spec.ts" {
		t.Errorf("From = %q, want app/stores/tests/account.spec.ts", e.From)
	}
	if e.To != "unresolved::useAccountStore.fetchPaymentList" {
		t.Errorf("To = %q, want unresolved::useAccountStore.fetchPaymentList", e.To)
	}
	for _, edge := range res.Edges {
		if edge.Kind == graph.EdgeCalls && edge.To == "unresolved::*.fetchPaymentList" {
			t.Errorf("un-upgraded duplicate member call edge remained: %+v", edge)
		}
	}
}

func TestPinia_VueScriptSetupCallbackAttribution(t *testing.T) {
	vue := `<template><div>payments</div></template>
<script setup lang="ts">
const accountStore = useAccountStore();
useLazyAsyncData('payments', () => accountStore.fetchPaymentList());
</script>
`
	res, err := NewVueExtractor().Extract("Profile.vue", []byte(vue))
	if err != nil {
		t.Fatal(err)
	}
	e := piniaPlaceholder(res.Edges, "fetchPaymentList")
	if e == nil {
		t.Fatalf("expected store-factory placeholder from Vue <script setup> callback")
	}
	if e.From != "Profile.vue" {
		t.Errorf("From = %q, want Profile.vue", e.From)
	}
	if e.To != "unresolved::useAccountStore.fetchPaymentList" {
		t.Errorf("To = %q, want unresolved::useAccountStore.fetchPaymentList", e.To)
	}
}

func TestPinia_ChainedAndDestructuredCalls(t *testing.T) {
	src := `const { fetchPaymentList, fetchAddresses: loadAddresses } = useAccountStore();
async function run() {
  await useAccountStore().fetchAddresses();
  await fetchPaymentList();
  await loadAddresses();
}
`
	res, err := NewTypeScriptExtractor().Extract("runner.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var addressesCount, paymentsCount int
	for _, e := range res.Edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if e.To == "unresolved::fetchPaymentList" || e.To == "unresolved::loadAddresses" {
			t.Errorf("stray bare call edge remained for destructured Pinia action: %+v", e)
		}
		if e.Meta != nil && e.Meta["via"] == "store-factory" {
			switch e.To {
			case "unresolved::useAccountStore.fetchAddresses":
				addressesCount++
			case "unresolved::useAccountStore.fetchPaymentList":
				paymentsCount++
			}
		}
	}
	if addressesCount != 2 {
		t.Errorf("fetchAddresses store-factory call count = %d, want 2 (chained + aliased destructured)", addressesCount)
	}
	if paymentsCount != 1 {
		t.Errorf("fetchPaymentList store-factory call count = %d, want 1", paymentsCount)
	}
}

func TestPinia_SameLineMultiStoreCallsDistinct(t *testing.T) {
	src := `const cart = useCartStore();
const account = useAccountStore();
async function resetAll() {
  await Promise.all([cart.reset(), account.reset()]);
}
`
	res, err := NewTypeScriptExtractor().Extract("reset.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
			got[e.To] = true
		}
	}
	for _, want := range []string{"unresolved::useCartStore.reset", "unresolved::useAccountStore.reset"} {
		if !got[want] {
			t.Errorf("missing store-factory call %q in %v", want, got)
		}
	}
}

func TestPinia_LexicalScopeIsolationAndParameterShadowing(t *testing.T) {
	src := `describe('isolation', () => {
  let accountStore: any;
  beforeEach(() => {
    accountStore = useAccountStore();
  });
  it('cart', () => {
    const store = useCartStore();
    store.reset();
  });
  it('order', () => {
    const store = useOrderStore();
    store.reset();
  });
  const shadowedHelper = (accountStore: { fetchPaymentList: () => void }) => {
    accountStore.fetchPaymentList();
  };
  shadowedHelper({ fetchPaymentList() {} });
});
`
	res, err := NewTypeScriptExtractor().Extract("isolation.spec.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
			got[e.To] = true
		}
	}
	if !got["unresolved::useCartStore.reset"] || !got["unresolved::useOrderStore.reset"] {
		t.Errorf("expected isolated sibling store resets, got %v", got)
	}
	if got["unresolved::useAccountStore.fetchPaymentList"] {
		t.Errorf("parameter-shadowed accountStore must not emit store-factory call: %v", got)
	}
}

func TestPinia_TypedMockDoesNotManufactureStoreEdge(t *testing.T) {
	src := `import { vi } from 'vitest';
import type { useAccountStore } from '~/stores/account';

const mock: Pick<ReturnType<typeof useAccountStore>, 'fetchAddresses'> = {
  fetchAddresses: vi.fn(),
};
mock.fetchAddresses();
`
	res, err := NewTypeScriptExtractor().Extract("mock.spec.ts", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Edges {
		if e.Meta != nil && e.Meta["via"] == "store-factory" {
			t.Errorf("typed mock must not emit store-factory edge: %+v", e)
		}
	}
}

func TestVueSFCImportRefs_ValueShorthandJSXAndParameterShadow(t *testing.T) {
	src := `import PaymentPage from '~/pages/account/payment/index.vue';
import { default as CardPage } from './Card.vue';
import RawTemplate from './Raw.vue?raw';
import type TypeOnlyPage from './TypeOnly.vue';

function mountPages() {
  renderWithI18n(PaymentPage, { components: { CardPage } });
  const raw = RawTemplate;
  return <PaymentPage />;
}

function Preview(PaymentPage: any) {
  return <PaymentPage />;
}
`
	res, err := NewTypeScriptExtractor().Extract("app/pages/payment/tests/index.spec.tsx", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	type refKey struct{ from, to string }
	vueRefs := map[refKey]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeReferences && e.Meta != nil && e.Meta["ref_context"] == "vue_import" {
			tpl, _ := e.Meta["template_name"].(string)
			vueRefs[refKey{e.From, e.To}] = tpl
		}
	}
	mountID := "app/pages/payment/tests/index.spec.tsx::mountPages"
	previewID := "app/pages/payment/tests/index.spec.tsx::Preview"
	if got := vueRefs[refKey{mountID, "unresolved::PaymentPage"}]; got != "PaymentPage" {
		t.Errorf("PaymentPage vue_import template_name = %q, want PaymentPage (refs=%v)", got, vueRefs)
	}
	if got := vueRefs[refKey{mountID, "unresolved::CardPage"}]; got != "CardPage" {
		t.Errorf("CardPage vue_import template_name = %q, want CardPage (refs=%v)", got, vueRefs)
	}
	if _, bad := vueRefs[refKey{mountID, "unresolved::RawTemplate"}]; bad {
		t.Errorf("query-asset .vue?raw import must not emit vue_import ref")
	}
	if _, bad := vueRefs[refKey{mountID, "unresolved::TypeOnlyPage"}]; bad {
		t.Errorf("type-only .vue import must not emit vue_import ref")
	}
	if _, bad := vueRefs[refKey{previewID, "unresolved::PaymentPage"}]; bad {
		t.Errorf("parameter-shadowed JSX <PaymentPage/> in Preview must not emit vue_import ref")
	}
}

func TestPinia_AmbiguousMultiGetterReassignmentAndShadowing(t *testing.T) {
	t.Run("sibling_describes_sharing_outer_let_bind_nothing", func(t *testing.T) {
		src := `let store: any;

describe('store A', () => {
  beforeEach(() => {
    store = useAlphaStore();
  });
  it('calls alpha reset', () => {
    store.reset();
  });
});

describe('store B', () => {
  beforeEach(() => {
    store = useBetaStore();
  });
  it('calls beta reset', () => {
    store.reset();
  });
});
`
		res, err := NewTypeScriptExtractor().Extract("stores/shared.spec.ts", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Edges {
			if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
				t.Fatalf("ambiguous shared outer store must bind nothing, got edge %+v", e)
			}
		}
	})

	t.Run("same_scope_reassignment_to_other_getter_or_mock_binds_nothing", func(t *testing.T) {
		src := `function testReassign() {
  let s: any = useAlphaStore();
  s.reset();
  s = useBetaStore();
  s.reset();
}

function testMockReassign(mockStore: any) {
  let s: any = useAlphaStore();
  s = mockStore;
  s.reset();
}
`
		res, err := NewTypeScriptExtractor().Extract("stores/reassign.spec.ts", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Edges {
			if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
				t.Fatalf("reassigned store must bind nothing, got edge %+v", e)
			}
		}
	})

	t.Run("inner_const_and_parameter_shadow_bind_nothing", func(t *testing.T) {
		src := `const store = useAlphaStore();

function innerConst(fake: any) {
  const store = fake;
  store.reset();
}

const innerParam = (store: any) => {
  store.reset();
};
`
		res, err := NewTypeScriptExtractor().Extract("stores/shadow.spec.ts", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Edges {
			if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
				t.Fatalf("shadowed store calls must bind nothing, got edge %+v", e)
			}
		}
	})

	t.Run("afterEach_nullish_reset_and_separate_describes_still_bind", func(t *testing.T) {
		src := `describe('alpha', () => {
  let store: any;
  beforeEach(() => { store = useAlphaStore(); });
  afterEach(() => { store = undefined; });
  it('runs alpha', () => { store.reset(); });
});

describe('beta', () => {
  let store: any;
  beforeEach(() => { store = useBetaStore(); });
  afterEach(() => { store = null; });
  it('runs beta', () => { store.reset(); });
});
`
		res, err := NewTypeScriptExtractor().Extract("stores/isolated.spec.ts", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, e := range res.Edges {
			if e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
				got[e.To] = true
			}
		}
		if !got["unresolved::useAlphaStore.reset"] || !got["unresolved::useBetaStore.reset"] {
			t.Fatalf("expected isolated describes to bind both getters, got %v", got)
		}
	})

	t.Run("non_pinia_store_tokens_skipped_by_fast_scan", func(t *testing.T) {
		for _, src := range []string{
			`export class StoreService { reset() {} }`,
			`const s = createStore(reducer); s.dispatch(action);`,
			`const s = useStore(); s.select(getUser);`,
			`export const BookStore = { buy() {} };`,
		} {
			if hasPiniaGetterToken([]byte(src)) {
				t.Fatalf("hasPiniaGetterToken(%q) = true, want false", src)
			}
		}
		if !hasPiniaGetterToken([]byte(`const s = useAccountStore(); s.fetchPaymentList();`)) {
			t.Fatal("hasPiniaGetterToken missed useAccountStore()")
		}
	})

	t.Run("vue_extractor_marks_script_only_parse_checked_scope", func(t *testing.T) {
		src := `<template><div>hello</div></template>
<script setup lang="ts">
const count = 1;
</script>`
		res, err := NewVueExtractor().Extract("Sample.vue", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Nodes) == 0 || res.Nodes[0].Meta["parse_checked_scope"] != "script" {
			t.Fatalf("expected fileNode parse_checked_scope=script, got %+v", res.Nodes[0].Meta)
		}
	})
}
