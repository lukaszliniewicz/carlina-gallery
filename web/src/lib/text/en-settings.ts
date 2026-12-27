const number = (count: number) => count.toLocaleString('en-GB');
const many = (one: string, other: string) => (count: number) => (count === 1 ? one : `${number(count)} ${other}`);
/** `day` is missing when it was today. */
type Moment = { day?: string; time: string };

/** The words of the settings. */
export const settingsTexts = {
  /** Folders that photos come from */
  sources: {
    help: 'The gallery shows the photos in these folders and looks for new ones by itself.',
    add: 'Add a folder',
    none: 'There are no folders yet.',
    loadProblem: 'The folders could not be loaded. Reload the page to try again.',
    connectFirst: 'To add a folder, connect your Nextcloud account first.',
    toAccount: 'Go to My account',
    serverHelp: 'Folders on this server have to be entered in compose.yaml before you can choose them here.',
    askAdministrator: 'An administrator can add folders.',
    where: 'Where are the photos?',
    inNextcloud: (account: string) => `Nextcloud, ${account}`,
    onServer: (root?: string) => (root ? `This server, ${root}` : 'This server'),
    whose: 'Which library do they belong to?',
    addThis: (folder: string) => `Add “${folder}”`,
    addAll: 'Add all of it',
    problems: {
      source_conflict: 'This folder, or one above or below it, is already in the gallery.',
      source_forbidden: 'You may not add this folder to the library.',
      source_not_found: 'The folder was not found.',
      invalid_source_input: 'This is not a folder that the gallery can use. Choose it from the list.'
    } as Record<string, string>,
    addProblem: 'The folder could not be added. Try again.',

    folder: 'Folder',
    allFiles: 'All files',
    placeFor: (place: string, library: string) => `${place}, for ${library}`,
    look: 'Look now',
    lookProblem: 'The gallery cannot look through the folder at the moment.',
    looking: 'Looking for new photos',
    lookingLeft: (folders: number) => `Looking for new photos, ${number(folders)} folders to go`,
    looked: ({ day, time }: Moment) => `Last looked through ${day ? `on ${day}` : 'today'} at ${time}`,
    looksSoon: 'The gallery looks through it in a moment',
    unavailableSince: ({ day, time }: Moment) => `Not available since ${day ?? 'today'} at ${time}`,
    photosStay: 'The photos that are already here stay visible.',
    triesNow: 'The gallery tries it again now.',
    photos: many('One photo', 'photos'),
    waiting: (count: number) => `${number(count)} on the way`,
    failed: (count: number) => `${number(count)} could not be read`,
    failedProblem: 'The list could not be loaded. Try again.',
    failedNone: 'There are none left.',
    failedLast: (count: number) => `These are the last ${number(count)}.`,
    retry: 'Try them all again',
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    leftOut: 'What is left out',
    examples: (names: string, all: boolean) => (all ? names : `For example ${names}`),
    chooseLater: 'You can choose folders as soon as it is available again.',
    remove: 'Remove',
    removeQuestion: (folder: string, library: string) => `Remove ${folder} from ${library}?`,
    removeHelp: 'Its photos disappear from the gallery, for everybody. The files stay as they are.',
    removeProblem: 'The folder could not be removed.',

    unavailable: {
      not_reachable: 'It does not answer.',
      not_found: 'The folder does not exist any more.',
      not_permitted: 'The gallery may not read the folder.',
      folder_empty: 'The folder is empty. Perhaps a drive is not connected.',
      other_folder: 'Something else is in its place. Perhaps another drive is connected.',
      password_refused: 'Nextcloud does not accept the password any more. Connect the account again.',
      nextcloud_off: 'An administrator has switched Nextcloud off.',
      not_offered: 'The folder is no longer available to the gallery on this server.'
    } as Record<string, string>,
    unavailableOther: 'It cannot be read.',
    failures: {
      not_found: 'The file was not found.',
      not_permitted: 'The gallery may not read the file.',
      changed: 'The file changed again and again.',
      unreadable: 'The file could not be read.',
      broken: 'The file is damaged, or of an unusual kind.'
    } as Record<string, string>,
    failureOther: 'The file could not be read.',
    skipped: {
      empty: many('One empty file', 'empty files'),
      link: many('One link to another place', 'links to other places'),
      name: many('One name that is too long or cannot be read', 'names that are too long or cannot be read'),
      not_found: many('One folder that Nextcloud lists but does not find', 'folders that Nextcloud lists but does not find'),
      not_permitted: many('One file or folder that the gallery may not read', 'files or folders that the gallery may not read'),
      other_drive: many('One folder on another drive. Add it as a folder of its own.', 'folders on other drives. Add them as folders of their own.'),
      special_file: many('One system file', 'system files'),
      storage_away: many('One external storage that is not connected', 'external storages that are not connected'),
      too_large: many('One photo above the size limit', 'photos above the size limit'),
      unreadable: many('One file or folder that cannot be read', 'files or folders that cannot be read'),
      unsupported: many('One file that is no photo, or of a kind that the gallery does not know', 'files that are no photos, or of a kind that the gallery does not know, such as videos')
    } as Record<string, (count: number) => string>,
    skippedOther: many('One other file', 'other files')
  },

  /** A walk through the folders of an account or of the server */
  picker: {
    folder: 'Folder',
    above: 'Folders above',
    all: 'All folders',
    more: 'Show more folders',
    tooMany: 'There are too many folders in it for a list. You can add the whole folder.',
    none: 'There are no other folders in it.',
    problems: {
      403: 'You may not look into this folder.',
      404: 'This folder is not there any more.',
      503: 'The folders cannot be reached at the moment.'
    } as Record<number, string>,
    problem: 'The folders could not be loaded.'
  },

  timeZone: {
    title: (library: string) => `Time zone of ${library}`,
    help: 'Photos show the time that the camera’s clock showed. Only photos whose date comes from the file itself need a time zone.',
    label: 'Time zone',
    saved: 'The time zone was changed.',
    loadProblem: 'The time zone could not be loaded. Try again shortly.',
    problem: 'The time zone could not be changed. Try again shortly.'
  },

  mapSettings: {
    question: 'Which map does Places show?',
    free: 'OpenFreeMap',
    freeHelp: 'A detailed map of the whole world, free and without an account. The browser requests the visible part of the map from openfreemap.org, so that service learns which areas are viewed. It receives no photos.',
    own: 'Another map',
    ownHelp: 'From your own map server or a provider you have an account with.',
    address: 'Address of the map style',
    addressHelp: 'A style for MapLibre. The map’s tiles, fonts and icons have to come from the same server as the style.',
    none: 'No map',
    noneHelp: 'Nothing is requested from other servers.',
    openMap: 'Open the map',
    invalid: 'This address cannot be used. Enter it in full, starting with https://',
    loadProblem: 'The map setting could not be loaded. Reload the page to try again.',
    problem: 'The map could not be saved. Try again.'
  },

  nextcloudServer: {
    question: 'Where is your Nextcloud?',
    address: 'Address',
    addressHelp: 'Each person connects their own account and chooses folders from it. Leave this empty if you do not use Nextcloud.',
    ownNetwork: 'The server is in my own network',
    ownNetworkHelp: 'For a device at home, or one that you reach through a VPN such as Tailscale.',
    test: 'Test the connection',
    testing: 'Testing…',
    tested: (version: string) => `Connected to Nextcloud ${version}.`,
    testProblem: 'The connection could not be tested. Try again.',
    saved: 'Saved. Everyone can now connect their account under My account.',
    savedOff: 'Saved. The gallery no longer uses Nextcloud.',
    loadProblem: 'The Nextcloud setting could not be loaded. Reload the page to try again.',
    problem: 'The server could not be saved. Try again.',
    moves: (accounts: number) => `${accounts === 1 ? 'One account is' : `${number(accounts)} accounts are`} connected at the present address. Change it only if the same Nextcloud has moved. Everyone then connects again, and photos, tags and albums stay.`,
    turnsOff: 'The gallery then stops looking for new photos in Nextcloud. Accounts, tags and albums stay, and saving the same address again continues where it stopped.',
    turnsOnAgain: (accounts: number) => `${accounts === 1 ? 'One account was' : `${number(accounts)} accounts were`} connected before. With the same address they continue at once. Enter another one only if the same Nextcloud has moved. Everyone then connects again.`,
    problems: {
      invalid_nextcloud_address: 'This address cannot be used. Enter it as in the browser, for example https://cloud.example.com',
      nextcloud_unreachable: 'Nothing answers at this address. Check the spelling, and whether the server is running.',
      nextcloud_certificate: 'The server has no valid certificate for this address. The gallery needs one that browsers accept.',
      nextcloud_private_address: 'This address leads to your own network. Tick the box above and test again.',
      nextcloud_public_address: 'This address leads to the internet. Untick the box above and test again.',
      not_nextcloud: 'A server answers at this address, but it is not Nextcloud.',
      nextcloud_maintenance: 'Nextcloud is in maintenance mode. Try again when that is over.',
      nextcloud_address_in_use: 'Accounts of another Nextcloud already use this address, so these cannot move there.'
    } as Record<string, string>
  },

  previewSettings: {
    question: 'How should the gallery prepare your photos?',
    help: 'The gallery shows smaller copies, so that pages open quickly. It makes them by itself and leaves your original files as they are.',
    inAdvance: 'Make the large previews in advance',
    inAdvanceHelp: 'Every photo then opens at once, for the price of more disk space. Without this, the large preview is made when somebody opens the photo for the first time.',
    waiting: (count: number) => `${many('One photo is', 'photos are')(count)} waiting for previews.`,
    ready: 'All previews are ready.',
    failed: (count: number) => `${many('One photo', 'photos')(count)} could not be read.`,
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    again: 'Make all previews again',
    againHelp: 'Only useful when previews look wrong, or when an update improves them. The present ones stay until the new ones are ready.',
    againProblem: 'The previews could not be ordered. Try again.',
    loadProblem: 'The previews setting could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  },

  importSettings: {
    question: 'How should new photos come in?',
    look: 'Look for new photos',
    lookHelp: 'In the folders of Nextcloud and of this server. Uploads in the browser appear at once.',
    everyMinutes: (minutes: number) => `every ${minutes} minutes`,
    everyHours: (hours: number) => (hours === 1 ? 'every hour' : hours === 24 ? 'once a day' : `every ${hours} hours`),
    largest: 'Largest file',
    largestHelp: 'The gallery leaves larger files out. When you raise this, the next look finds them.',
    space: 'Space for files on their way',
    spaceHelp: 'Photos from Nextcloud are copied to this server for a moment while previews are made. More space helps when many large files arrive together.',
    invalid: 'These limits do not fit together.',
    loadProblem: 'The import settings could not be loaded. Reload the page to try again.',
    problem: 'The limits could not be saved. Try again.'
  },

  /** Search by meaning in one library */
  searchSettings: {
    title: (library: string) => `Search by meaning in ${library}`,
    noModel: 'There is no model for search yet.',
    connect: 'Connect one',
    find: 'Find photos by what they show',
    findHelp: 'You can then search for “children on a beach”, without tags or names.',
    modelLooks: (model: string) => `${model} looks at every photo for this, and at new ones as they arrive.`,
    paused: 'New photos are waiting, because the person who switched this on no longer manages the library.',
    switchOn: 'Switch it on again',
    switchOnProblem: 'The search could not be switched on. Try again.',
    noAnswer: (model: string) => `${model} does not answer at the moment.`,
    ready: (count: number) => `${many('One photo', 'photos')(count)} can be found.`,
    waiting: (count: number) => `${many('One photo is', 'photos are')(count)} waiting.`,
    failed: (count: number) => `${many('One photo has', 'photos have')(count)} failed.`,
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    which: (model: string) => `Which photos may ${model} have?`,
    whichNext: (model: string) => `The gallery is changing to ${model}. Which photos may it have?`,
    whichHelp: 'It does not belong to the gallery. It gets a smaller copy of each photo, and the text of every search.',
    uploaded: 'Uploaded photos',
    otherFolder: 'A folder of somebody else',
    serverFolder: 'Folder on the server',
    accountFolder: (account: string, folder?: string) => `${account}, ${folder ? `folder ${folder}` : 'all files'}`,
    ownerDecides: 'Only the person whose folder it is can decide this.',
    managerDecides: 'Only an owner or manager of the library can decide this.',
    outdated: 'Something has changed since you allowed it. Confirm it again.',
    forbidden: 'You cannot decide this. Your role in the library, or the folder, may have changed. Reload the page.',
    modelChanged: 'The gallery uses another model by now. Reload the page.',
    loadProblem: 'The search settings could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  }
};
