import { defineComponent, h, type PropType } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { createPinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminGroup } from "@/types";
import GroupsView from "@/views/admin/GroupsView.vue";

const {
  listGroups,
  getAllGroups,
  getModelAllowlistCandidates,
  getUsageSummary,
  getCapacitySummary,
  getLiveCapability,
  createGroup,
  updateGroup,
} = vi.hoisted(() => ({
  listGroups: vi.fn(),
  getAllGroups: vi.fn(),
  getModelAllowlistCandidates: vi.fn(),
  getUsageSummary: vi.fn(),
  getCapacitySummary: vi.fn(),
  getLiveCapability: vi.fn(),
  createGroup: vi.fn(),
  updateGroup: vi.fn(),
}));

vi.mock("@/api/admin", () => ({
  adminAPI: {
    groups: {
      list: listGroups,
      getAll: getAllGroups,
      getModelAllowlistCandidates,
      getUsageSummary,
      getCapacitySummary,
      getLiveCapability,
      create: createGroup,
      update: updateGroup,
      delete: vi.fn(),
      duplicate: vi.fn(),
      updateSortOrder: vi.fn(),
    },
    accounts: {
      list: vi.fn(),
      getById: vi.fn(),
    },
  },
}));

vi.mock("@/stores/auth", () => ({
  useAuthStore: () => ({ isSimpleMode: false }),
}));

vi.mock("@/stores/app", () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
  }),
}));

vi.mock("@/stores/onboarding", () => ({
  useOnboardingStore: () => ({
    isCurrentStep: vi.fn(() => false),
    nextStep: vi.fn(),
  }),
}));

vi.mock("vue-i18n", async () => {
  const actual = await vi.importActual<typeof import("vue-i18n")>("vue-i18n");
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  };
});

const baseGroup = {
  id: 33,
  name: "Gemini Image Group",
  description: null,
  platform: "gemini",
  rate_multiplier: 1,
  rpm_limit: 0,
  is_exclusive: false,
  status: "active",
  subscription_type: "standard",
  daily_limit_usd: null,
  weekly_limit_usd: null,
  monthly_limit_usd: null,
  long_context_pricing_enabled: true,
  force_openai_fast: false,
  force_openai_ultrafast: false,
  free_openai_fast: false,
  model_pricing: [],
  profit_control_enabled: false,
  profit_min_margin: 0,
  profit_safety_buffer: 0,
  allow_image_generation: true,
  allow_batch_image_generation: false,
  image_count_billing: true,
  image_rate_independent: false,
  image_rate_multiplier: 1,
  batch_image_discount_multiplier: 0.5,
  batch_image_hold_multiplier: 0.6,
  image_price_1k: null,
  image_price_2k: null,
  image_price_4k: null,
  video_rate_independent: false,
  video_rate_multiplier: 1,
  video_price_480p: null,
  video_price_720p: null,
  video_price_1080p: null,
  web_search_price_per_call: null,
  search_price_per_1k: null,
  audio_realtime_price_per_min: null,
  audio_tts_price_per_million_chars: null,
  audio_stt_price_per_hour: null,
  peak_rate_enabled: false,
  peak_start: "",
  peak_end: "",
  peak_rate_multiplier: 1,
  claude_code_only: false,
  fallback_group_id: null,
  fallback_group_id_on_invalid_request: null,
  allow_messages_dispatch: false,
  allow_live: false,
  require_oauth_only: false,
  require_privacy_set: false,
  created_at: "2026-12-11T00:00:00Z",
  updated_at: "2026-12-11T00:00:00Z",
  model_routing: null,
  model_routing_enabled: false,
  mcp_xml_inject: true,
  supported_model_scopes: [],
  account_count: 1,
  active_account_count: 1,
  rate_limited_account_count: 0,
  model_allowlist: undefined,
  codex_models_manifest_config: {
    enabled: false,
    account_ids: [],
    fallback_to_scheduler: false,
  },
  sort_order: 10,
} satisfies AdminGroup;

const AppLayoutStub = defineComponent({
  template: "<main><slot /></main>",
});

const TablePageLayoutStub = defineComponent({
  template:
    '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>',
});

const DataTableStub = defineComponent({
  props: {
    data: { type: Array, default: () => [] },
  },
  template:
    '<div><div v-if="data.length"><slot name="cell-actions" :row="data[0]" /></div></div>',
});

const BaseDialogStub = defineComponent({
  props: {
    show: { type: Boolean, default: false },
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
});

const SelectStub = defineComponent({
  name: "SelectStub",
  props: {
    modelValue: { type: [String, Number, null] as PropType<string | number | null>, default: "" },
    options: {
      type: Array as PropType<Array<{ value: string | number; label: string }>>,
      default: () => [],
    },
    disabled: { type: Boolean, default: false },
  },
  emits: ["update:modelValue", "change"],
  setup(props, { emit, attrs }) {
    return () =>
      h(
        "select",
        {
          ...attrs,
          value: props.modelValue ?? "",
          disabled: props.disabled,
          onChange: (event: Event) => {
            const val = (event.target as HTMLSelectElement).value;
            emit("update:modelValue", val);
            emit("change", val);
          },
        },
        props.options.map((opt) =>
          h("option", { key: String(opt.value), value: opt.value }, opt.label),
        ),
      );
  },
});

const GroupI18nFieldStub = defineComponent({
  name: "GroupI18nField",
  props: {
    modelValue: { type: String, default: "" },
  },
  emits: ["update:modelValue", "update:i18n"],
  setup(props, { emit, attrs }) {
    return () =>
      h("input", {
        ...attrs,
        value: props.modelValue,
        onInput: (event: Event) =>
          emit("update:modelValue", (event.target as HTMLInputElement).value),
      });
  },
});

const ValidatingFieldStub = defineComponent({
  setup(_, { expose }) {
    expose({ validate: () => true, resetValidation: () => undefined });
    return () => h("div");
  },
});

const mountView = () =>
  mount(GroupsView, {
    global: {
      plugins: [createPinia()],
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: DataTableStub,
        Pagination: true,
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        EmptyState: true,
        Select: SelectStub,
        GroupI18nField: GroupI18nFieldStub,
        PlatformIcon: true,
        Icon: true,
        HelpTooltip: true,
        Toggle: true,
        GroupCapacityBadge: true,
        GroupRateMultipliersModal: true,
        GroupRPMOverridesModal: true,
        ReasoningEffortPolicyFields: ValidatingFieldStub,
        CodexManifestAccountsField: ValidatingFieldStub,
        PricingEntryCard: true,
        VueDraggable: true,
      },
    },
  });

const findCheckboxByLabel = (container: ReturnType<ReturnType<typeof mountView>["get"]>, key: string) => {
  const label = container.findAll("label").find((el) => el.text().includes(key));
  return label ? label.find('input[type="checkbox"]') : null;
};

const imagePriceLabels = (container: ReturnType<ReturnType<typeof mountView>["get"]>) =>
  container
    .findAll("label.input-label")
    .map((el) => el.text())
    .filter((text) => /^(1K|2K|4K|8K|low|medium|high) \(\$\)$/.test(text));

describe("GroupsView gemini image_count_billing support", () => {
  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    getAllGroups.mockReset();
    getModelAllowlistCandidates.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();
    createGroup.mockReset();
    updateGroup.mockReset();

    listGroups.mockResolvedValue({
      items: [],
      total: 0,
      page: 1,
      page_size: 20,
      pages: 0,
    });
    getAllGroups.mockResolvedValue([]);
    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    createGroup.mockResolvedValue({});
    updateGroup.mockResolvedValue({});
  });

  it("shows image_count_billing in create modal for gemini when allow_image_generation is true and preserves true on submit", async () => {
    const wrapper = mountView();
    await flushPromises();

    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-name"]').setValue("Gemini NB3");
    await createForm.get('[data-tour="group-form-platform"]').setValue("gemini");
    await flushPromises();

    const countBillingCheckbox = findCheckboxByLabel(
      createForm,
      "admin.groups.imagePricing.perImageBilling",
    );
    expect(countBillingCheckbox?.exists()).toBe(true);

    await countBillingCheckbox!.setValue(true);
    await flushPromises();

    await createForm.trigger("submit");
    await flushPromises();

    expect(createGroup).toHaveBeenCalledTimes(1);
    expect(createGroup.mock.calls[0][0]).toMatchObject({
      platform: "gemini",
      allow_image_generation: true,
      image_count_billing: true,
    });

    wrapper.unmount();
  });

  it("hides image_count_billing and resets it to false for gemini when allow_image_generation is disabled", async () => {
    const wrapper = mountView();
    await flushPromises();

    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-name"]').setValue("Gemini No Image");
    await createForm.get('[data-tour="group-form-platform"]').setValue("gemini");
    await flushPromises();

    const countBillingCheckbox = findCheckboxByLabel(
      createForm,
      "admin.groups.imagePricing.perImageBilling",
    );
    expect(countBillingCheckbox?.exists()).toBe(true);
    await countBillingCheckbox!.setValue(true);
    await flushPromises();

    const allowImageCheckbox = findCheckboxByLabel(
      createForm,
      "admin.groups.imagePricing.allowImageGeneration",
    );
    expect(allowImageCheckbox?.exists()).toBe(true);
    await allowImageCheckbox!.setValue(false);
    await flushPromises();

    expect(
      findCheckboxByLabel(createForm, "admin.groups.imagePricing.perImageBilling"),
    ).toBeNull();

    await createForm.trigger("submit");
    await flushPromises();

    expect(createGroup).toHaveBeenCalledTimes(1);
    expect(createGroup.mock.calls[0][0]).toMatchObject({
      platform: "gemini",
      allow_image_generation: false,
      image_count_billing: false,
    });

    wrapper.unmount();
  });

  it("resets image_count_billing to false in create modal when switching from gemini to anthropic", async () => {
    const wrapper = mountView();
    await flushPromises();

    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-name"]').setValue("Anthropic Group");
    await createForm.get('[data-tour="group-form-platform"]').setValue("gemini");
    await flushPromises();

    const countBillingCheckbox = findCheckboxByLabel(
      createForm,
      "admin.groups.imagePricing.perImageBilling",
    );
    expect(countBillingCheckbox?.exists()).toBe(true);
    await countBillingCheckbox!.setValue(true);
    await flushPromises();

    await createForm.get('[data-tour="group-form-platform"]').setValue("anthropic");
    await flushPromises();

    expect(
      findCheckboxByLabel(createForm, "admin.groups.imagePricing.perImageBilling"),
    ).toBeNull();

    await createForm.trigger("submit");
    await flushPromises();

    expect(createGroup).toHaveBeenCalledTimes(1);
    expect(createGroup.mock.calls[0][0]).toMatchObject({
      platform: "anthropic",
      image_count_billing: false,
    });

    wrapper.unmount();
  });

  it("shows image_count_billing in edit modal for gemini with allow_image_generation=true and keeps true on submit", async () => {
    listGroups.mockResolvedValue({
      items: [baseGroup],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });
    const wrapper = mountView();
    await flushPromises();

    const editButton = wrapper
      .findAll("button")
      .find((button) => button.text().includes("common.edit"));
    expect(editButton).toBeTruthy();
    await editButton!.trigger("click");
    await flushPromises();

    const editForm = wrapper.get("#edit-group-form");
    const countBillingCheckbox = findCheckboxByLabel(
      editForm,
      "admin.groups.imagePricing.perImageBilling",
    );
    expect(countBillingCheckbox?.exists()).toBe(true);
    expect((countBillingCheckbox!.element as HTMLInputElement).checked).toBe(true);

    await editForm.trigger("submit");
    await flushPromises();

    expect(updateGroup).toHaveBeenCalledTimes(1);
    expect(updateGroup.mock.calls[0][0]).toBe(baseGroup.id);
    expect(updateGroup.mock.calls[0][1]).toMatchObject({
      platform: "gemini",
      allow_image_generation: true,
      image_count_billing: true,
    });

    wrapper.unmount();
  });

  it("keeps image_count_billing hidden and resets it to false on submit for anthropic in edit modal", async () => {
    listGroups.mockResolvedValue({
      items: [
        {
          ...baseGroup,
          id: 99,
          name: "Anthropic Group",
          platform: "anthropic",
          allow_image_generation: true,
          image_count_billing: true,
        },
      ],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });
    const wrapper = mountView();
    await flushPromises();

    const editButton = wrapper
      .findAll("button")
      .find((button) => button.text().includes("common.edit"));
    expect(editButton).toBeTruthy();
    await editButton!.trigger("click");
    await flushPromises();

    const editForm = wrapper.get("#edit-group-form");
    expect(
      findCheckboxByLabel(editForm, "admin.groups.imagePricing.perImageBilling"),
    ).toBeNull();

    await editForm.trigger("submit");
    await flushPromises();

    expect(updateGroup).toHaveBeenCalledTimes(1);
    expect(updateGroup.mock.calls[0][0]).toBe(99);
    expect(updateGroup.mock.calls[0][1]).toMatchObject({
      platform: "anthropic",
      image_count_billing: false,
    });

    wrapper.unmount();
  });

  // 上游 v0.2.31 加了分组 8K 价；二开的 OpenAI / Grok 生图仍按 1K/2K/4K 三档计费，填了 8K 也不生效，
  // 所以 8K 输入框只给 Gemini 系分组，且不能混进质量档。
  it.each([
    ["gemini", ["1K ($)", "2K ($)", "4K ($)", "8K ($)"]],
    ["composite", ["1K ($)", "2K ($)", "4K ($)", "8K ($)"]],
    ["openai", ["1K ($)", "2K ($)", "4K ($)"]],
    ["grok", ["1K ($)", "2K ($)", "4K ($)"]],
  ])("shows the image price tiers that %s groups are actually billed by", async (platform, labels) => {
    const wrapper = mountView();
    await flushPromises();
    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-platform"]').setValue(platform);
    await flushPromises();

    expect(imagePriceLabels(createForm)).toEqual(labels);
    wrapper.unmount();
  });

  it("replaces size tiers with quality tiers for OpenAI quality billing without leaking 8K", async () => {
    const wrapper = mountView();
    await flushPromises();
    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-platform"]').setValue("openai");
    await flushPromises();
    await findCheckboxByLabel(createForm, "admin.groups.imagePricing.qualityBilling")!.setValue(true);
    await flushPromises();

    expect(imagePriceLabels(createForm)).toEqual(["low ($)", "medium ($)", "high ($)"]);
    wrapper.unmount();
  });

  it("submits the 8K price and sends a cleared 8K input as null", async () => {
    const wrapper = mountView();
    await flushPromises();
    await wrapper.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();

    const createForm = wrapper.get("#create-group-form");
    await createForm.get('[data-tour="group-form-name"]').setValue("Gemini NB3 8K");
    await createForm.get('[data-tour="group-form-platform"]').setValue("gemini");
    await flushPromises();
    const input8K = createForm
      .findAll("label.input-label")
      .find((el) => el.text() === "8K ($)")!
      .element.parentElement!.querySelector("input")!;

    input8K.value = "0.35";
    input8K.dispatchEvent(new Event("input"));
    await createForm.trigger("submit");
    await flushPromises();
    expect(createGroup.mock.calls[0][0]).toMatchObject({ image_price_8k: 0.35 });

    wrapper.unmount();
    createGroup.mockClear();

    const second = mountView();
    await flushPromises();
    await second.get('[data-tour="groups-create-btn"]').trigger("click");
    await flushPromises();
    const form = second.get("#create-group-form");
    await form.get('[data-tour="group-form-name"]').setValue("Gemini NB3 cleared");
    await form.get('[data-tour="group-form-platform"]').setValue("gemini");
    await flushPromises();
    const cleared = form
      .findAll("label.input-label")
      .find((el) => el.text() === "8K ($)")!
      .element.parentElement!.querySelector("input")!;
    cleared.value = "";
    cleared.dispatchEvent(new Event("input"));
    await form.trigger("submit");
    await flushPromises();
    expect(createGroup.mock.calls[0][0].image_price_8k).toBeNull();
    second.unmount();
  });
});
