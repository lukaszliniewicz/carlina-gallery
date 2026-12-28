import type { Photo } from '../photos/api';
import { previewStore, previewURL, type Preview, type PreviewedPhoto } from '../previews.svelte';

export const previewed = ({ id, version, previews }: Photo): PreviewedPhoto => ({ asset_id: id, revision_id: version, previews });

export const sourceSet = (choices: Preview[]) => choices.map((choice) => `${previewURL(choice)} ${choice.width}w`).join(', ');

/** The browser could not load a picture, so the server has to look after its file. */
export function reportBroken(photo: PreviewedPhoto, choices: Preview[], { currentTarget }: Event) {
  const address = (currentTarget as HTMLImageElement).currentSrc;
  const broken = choices.find((choice) => address.endsWith(previewURL(choice)));
  if (broken) previewStore.broken(photo, broken);
}
