import { ask } from './request';

export const MAPLIBRE_WORKER_URL = '/vendor/maplibre-gl-worker-6.4.1.mjs';

/** A free map of the whole world that needs no account. */
export const OPEN_FREE_MAP_STYLE = 'https://tiles.openfreemap.org/styles/liberty';

export type MapChoice = {
  /** The address of a MapLibre style. It is empty when there is no map. */
  style_url: string;
};

export const getMap = () => ask<MapChoice>('/api/v1/maps/config');
export const saveMap = (address: string) => ask<MapChoice>('/api/v1/admin/settings/map', { method: 'PUT', body: { style_url: address } });
