import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import type { ModelPlazaModel, ModelPlazaResponse } from '@/api/modelPlazaLegacy'
import ModelPlazaView from '@/views/user/ModelPlazaView.vue'

const { getModelPlaza } = vi.hoisted(() => ({
  getModelPlaza: vi.fn(),
}))

vi.mock('@/api/modelPlazaLegacy', () => ({
  getModelPlaza,
  modelPlazaAPI: { getModelPlaza },
  default: { getModelPlaza },
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
  }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

const buildImageModel = (
  name: string,
  overrides: Partial<ModelPlazaModel> = {},
): ModelPlazaModel => ({
  name,
  platform: 'gemini',
  billing_mode: 'image',
  input_price: null,
  output_price: null,
  cache_write_price: null,
  cache_read_price: null,
  image_input_price: null,
  image_output_price: null,
  per_request_price: null,
  image_tiers: null,
  ...overrides,
})

const buildResponse = (models: ModelPlazaModel[], imageMultiplier = 1): ModelPlazaResponse => ({
  groups: [
    {
      id: 33,
      name: 'Gemini Image',
      platform: 'gemini',
      subscription_type: 'standard',
      is_exclusive: false,
      rate_multiplier: 1,
      user_rate_multiplier: null,
    },
  ],
  selected_group_id: 33,
  token_multiplier: 1,
  image_multiplier: imageMultiplier,
  image_quality_billing: false,
  models,
})

const mountView = async (models: ModelPlazaModel[], imageMultiplier = 1) => {
  getModelPlaza.mockResolvedValue(buildResponse(models, imageMultiplier))
  const wrapper = mount(ModelPlazaView, {
    global: {
      stubs: {
        AppLayout: { template: '<main><slot /></main>' },
        Icon: true,
        PlatformIcon: true,
      },
    },
  })
  await flushPromises()
  return wrapper
}

const getTierBadgesForModel = (wrapper: ReturnType<typeof mount>, modelName: string) => {
  const row = wrapper.findAll('tbody tr').find((tr) => tr.find('td').text().trim() === modelName)
  expect(row, `expected row for model ${modelName}`).toBeTruthy()
  return row!
    .findAll('td[colspan="6"] > div > span')
    .map((badge) => {
      const spans = badge.findAll('span')
      return {
        label: spans[0]?.text().trim() ?? '',
        price: spans[1]?.text().trim() ?? '',
        classes: badge.classes(),
      }
    })
}

describe('ModelPlazaView 8K image pricing tiers', () => {
  beforeEach(() => {
    getModelPlaza.mockReset()
  })

  it('renders 4 tier badges including 8K when price_1k/2k/4k/8k are present', async () => {
    const wrapper = await mountView(
      [
        buildImageModel('gemini-nano-banana-3', {
          image_tiers: {
            price_1k: 0.04,
            price_2k: 0.06,
            price_4k: 0.12,
            price_8k: 0.35,
            price_low: null,
            price_medium: null,
            price_high: null,
          },
        }),
      ],
      2,
    )

    const badges = getTierBadgesForModel(wrapper, 'gemini-nano-banana-3')
    expect(badges.map(({ label, price }) => ({ label, price }))).toEqual([
      { label: '1K', price: '$0.08' },
      { label: '2K', price: '$0.12' },
      { label: '4K', price: '$0.24' },
      { label: '8K', price: '$0.7' },
    ])
    expect(badges[3].classes).toEqual(
      expect.arrayContaining(['border-rose-200', 'bg-rose-50', 'text-rose-700']),
    )

    wrapper.unmount()
  })

  it('renders only 1K/2K/4K and omits 8K when price_8k is null or undefined', async () => {
    const wrapper = await mountView([
      buildImageModel('model-with-null-8k', {
        image_tiers: {
          price_1k: 0.04,
          price_2k: 0.06,
          price_4k: 0.12,
          price_8k: null,
          price_low: null,
          price_medium: null,
          price_high: null,
        },
      }),
      buildImageModel('model-without-8k', {
        image_tiers: {
          price_1k: 0.04,
          price_2k: 0.06,
          price_4k: 0.12,
          price_low: null,
          price_medium: null,
          price_high: null,
        },
      }),
    ])

    for (const modelName of ['model-with-null-8k', 'model-without-8k']) {
      const badges = getTierBadgesForModel(wrapper, modelName)
      expect(badges.map(({ label, price }) => ({ label, price }))).toEqual([
        { label: '1K', price: '$0.04' },
        { label: '2K', price: '$0.06' },
        { label: '4K', price: '$0.12' },
      ])
    }

    wrapper.unmount()
  })

  it('still enters the size branch and shows 8K when only free price_8k: 0 is returned', async () => {
    const wrapper = await mountView([
      buildImageModel('free-8k-only', {
        per_request_price: null,
        image_tiers: {
          price_1k: null,
          price_2k: null,
          price_4k: null,
          price_8k: 0,
          price_low: null,
          price_medium: null,
          price_high: null,
        },
      }),
      buildImageModel('free-8k-with-flat-fallback', {
        per_request_price: 0.5,
        image_tiers: {
          price_1k: null,
          price_2k: null,
          price_4k: null,
          price_8k: 0,
          price_low: null,
          price_medium: null,
          price_high: null,
        },
      }),
    ])

    for (const modelName of ['free-8k-only', 'free-8k-with-flat-fallback']) {
      const badges = getTierBadgesForModel(wrapper, modelName)
      expect(badges.map(({ label, price }) => ({ label, price }))).toEqual([
        { label: '1K', price: '-' },
        { label: '2K', price: '-' },
        { label: '4K', price: '-' },
        { label: '8K', price: '$0' },
      ])
      expect(badges[3].classes).toEqual(
        expect.arrayContaining(['border-rose-200', 'bg-rose-50', 'text-rose-700']),
      )
    }

    wrapper.unmount()
  })
})
