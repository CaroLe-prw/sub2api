import type { UserAvailableChannel } from '@/api/channels'
import type { ModelPlazaGroup, PlazaModel } from '@/api/modelPlaza'
import type { CatalogModel } from '@/components/channels/catalog'
import { normalizePriceCurrency } from '@/utils/channelCurrency'

function channelPricing(model: PlazaModel) {
  return model.channel_pricing === undefined ? model.pricing : model.channel_pricing
}

/** Share catalog presentation, not the authenticated channels endpoint or its billing semantics. */
export function plazaCatalogRows(groups: ModelPlazaGroup[]): UserAvailableChannel[] {
  return [...groups]
    .sort((a, b) =>
      (a.user_rate_multiplier ?? a.rate_multiplier) - (b.user_rate_multiplier ?? b.rate_multiplier) ||
      a.name.localeCompare(b.name)
    )
    .flatMap((group) => group.models.map((model) => ({
      name: group.name,
      description: group.description,
      price_currency: model.price_currency,
      platforms: [{
        platform: group.platform,
        groups: [group],
        supported_models: [{ name: model.name, platform: model.platform, pricing: channelPricing(model) }]
      }]
    })))
}

/** Keep only this quote's visible groups/models; preserve all original billing metadata. */
export function plazaDetailGroups(entry: CatalogModel, groupsById: Map<number, ModelPlazaGroup>): ModelPlazaGroup[] {
  const ids = new Set(entry.sources.flatMap((source) => source.groups.map((group) => group.id)))
  return [...ids].flatMap((id) => {
    const group = groupsById.get(id)
    if (!group) return []
    const models = group.models.filter((model) =>
      model.name === entry.model.name &&
      (model.platform || group.platform) === entry.model.platform &&
      normalizePriceCurrency(model.price_currency) === entry.priceCurrency &&
      JSON.stringify(channelPricing(model)) === JSON.stringify(entry.model.pricing)
    )
    return models.length ? [{ ...group, models }] : []
  })
}
