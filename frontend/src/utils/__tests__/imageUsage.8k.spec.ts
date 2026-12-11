import { describe, expect, it } from 'vitest'

import {
  formatImageBillingSize,
  formatImageBillingTier,
  formatImageSizeBreakdown,
} from '@/utils/imageUsage'

const t = ((key: string) => key) as unknown as Parameters<typeof formatImageBillingSize>[1]

describe('imageUsage 8K and mixed billing helpers', () => {
  it('recognizes 8K as a known standardized billing size', () => {
    expect(formatImageBillingSize({ image_size: '8K' } as never, t)).toBe('8K')
    expect(formatImageBillingSize({ image_size: 'mixed' } as never, t)).toBe('mixed')
    expect(formatImageBillingSize({ image_size: '16K' } as never, t)).toBe(
      'usage.imageSizeLegacyUnstandardized: 16K',
    )
  })

  it('renders mixed and 8K billing tiers, including fallback from image_size', () => {
    expect(
      formatImageBillingTier({ billing_tier: 'mixed', image_size: 'mixed' } as never, t),
    ).toBe('mixed')
    expect(formatImageBillingTier({ billing_tier: '8K', image_size: '8K' } as never, t)).toBe('8K')
    expect(formatImageBillingTier({ billing_tier: null, image_size: '8K' } as never, t)).toBe('8K')
  })

  it('formats 8K in size breakdown and ignores non-size keys like image_cache_read_tokens', () => {
    expect(
      formatImageSizeBreakdown({
        image_size_breakdown: { '2K': 1, '8K': 2, image_cache_read_tokens: 100 },
      } as never),
    ).toBe('2K x 1, 8K x 2')
  })

  it('keeps canonical 1K -> 2K -> 4K -> 8K ordering and drops zero or non-size entries', () => {
    expect(
      formatImageSizeBreakdown({
        image_size_breakdown: { '8K': 3, '4K': 2, '2K': 4, '1K': 1 },
      } as never),
    ).toBe('1K x 1, 2K x 4, 4K x 2, 8K x 3')
    expect(
      formatImageSizeBreakdown({
        image_size_breakdown: { '8K': 0, image_cache_read_tokens: 500 },
      } as never),
    ).toBe('')
  })
})
