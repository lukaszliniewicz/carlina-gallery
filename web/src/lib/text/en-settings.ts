const number = (count: number) => count.toLocaleString('en-GB');
/** What a test has shown, such as "3.4 photos a second" or "one photo in 4 seconds" */
function pace(perSecond: number) {
  const few = (measured: number) => measured.toLocaleString('en-GB', { maximumSignificantDigits: 2 });
  if (few(perSecond) === '1') return 'one photo a second';
  return perSecond > 1 ? `${few(perSecond)} photos a second` : `one photo in ${few(1 / perSecond)} seconds`;
}
const many = (one: string, other: string) => (count: number) => (count === 1 ? one : `${number(count)} ${other}`);
/** `day` is missing when it was today. */
type Moment = { day?: string; time: string };

/** The words of the settings. */
export const settingsTexts = {
  /** Folders that photos come from */
  progress: {
    help: 'The gallery does all of this by itself, also while nobody has it open.',
    none: 'Nothing is going on. As soon as there are photos, this page shows what the gallery does with them.',
    photosFrom: (folder: string) => `Photos from “${folder}”`,
    descriptions: (name: string) => `Descriptions: ${name}`,
    allHere: 'All photos are here.',
    of: (done: string, all: string) => `${done} of ${all}`,
    /** A rough time such as "3 hours" */
    left: (time: string) => `About ${time} to go`,
    look: 'This does not go on at the moment. Its settings say why.',
    program: 'Waiting for a connected program.'
  },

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
    addTicked: 'Add what is ticked',
    everything: 'Everything in it comes in, new folders too.',
    leaveOut: 'Leave folders out',
    another: 'Choose another folder',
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
    notices: (seconds: number) =>
      seconds === 0 ? 'Changes appear within seconds' : `The gallery looks for changes every ${seconds < 120 ? many('second', 'seconds')(seconds) : many('minute', 'minutes')(Math.round(seconds / 60))}`,
    unavailableSince: ({ day, time }: Moment) => `Not available since ${day ?? 'today'} at ${time}`,
    photosStay: 'The photos that are already here stay visible.',
    paused: 'Nothing new arrives',
    pausedHelp: 'The account of the person who added this folder is switched off.',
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
    removeHelp: 'Its photos disappear from the gallery, for everybody. The files stay as they are. If you add the folder again, the photos come back with their albums and tags.',
    removeProblem: 'The folder could not be removed.',

    unavailable: {
      not_reachable: 'It does not answer.',
      not_found: 'The folder does not exist any more.',
      not_permitted: 'The gallery may not read the folder.',
      folder_empty: 'The folder is empty. Perhaps a drive is not connected.',
      other_folder: 'Something else is in its place. Perhaps another drive is connected. If it is the right one, remove the folder here and add it again.',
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
      broken: 'The file is damaged, or of an unusual kind.',
      unsupported: 'It has several pictures in it, for example an animation. The gallery cannot show that yet.',
      too_many_pixels: 'It has more pixels than the gallery can read.',
      interrupted: 'The gallery was interrupted several times while it read the file.'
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

  /** What the gallery may do with the files in a folder on the server */
  mayChange: {
    title: 'What the gallery may do here',
    look: 'Only look',
    lookHelp: 'The gallery shows the photos and changes nothing in the folder.',
    change: 'Change files too',
    changeHelp: 'You can upload photos into this folder, sort them into other folders, rename them and move them to the trash.',
    question: (folder: string) => `Let the gallery change files in “${folder}”?`,
    means: (library: string, others: string) => [
      `Everybody who may change photos in ${library} can upload some into this folder, also from a phone.`,
      `Whoever manages ${library} can rename, move and delete the photos and folders in it, also those that somebody else has put there.`,
      'Photos in the trash go into a hidden folder in it, named “.carlina-trash”. They can be restored, and they need their space until the owner of the library deletes them for good.',
      ...(others ? [`This folder is also shown in ${others}. What goes to the trash is gone there as well.`] : [])
    ],
    nextcloud: 'Does the folder belong to Nextcloud?',
    nextcloudHelp:
      'Then Nextcloud only sees changes after it has scanned the folder, or if you say here afterwards which folder it is there. A photo that was moved is a new file for it, without its shares and favourites, and what is deleted here is not in the trash of Nextcloud. If you connect your Nextcloud account instead and add the folder there, none of this happens.',
    inNextcloud:
      'It does what you ask it to do, as far as Nextcloud lets you: make folders, and rename, move or delete photos and folders. Nobody else can change these files from here. Shares and favourites stay, and what you delete goes to the trash of Nextcloud.',
    allow: 'Let it change files',
    trying: 'The gallery is trying whether it can…',
    on: 'The gallery may change files in this folder now.',
    off: 'The gallery only looks now. What is in the trash of this folder stays there.',
    problem: 'This could not be changed. Try again.',
    problems: {
      folder_away: 'The folder is not there at the moment. Perhaps its drive is not connected.',
      folder_read_only: 'The gallery can only read this folder. Take away the “:ro” behind it in compose.override.yaml, run “docker compose up --detach” and try again.',
      folder_not_permitted: 'The gallery runs as a user who may not change files in this folder. The instructions for installing it say how to give it another one.',
      folder_disk_full: 'The disk with this folder is full.',
      folder_drive_unsuitable: 'On this drive, the gallery cannot move a file without the risk of replacing another one. So it only looks.',
      folder_changed: 'Something in the folder has just changed. Try again.'
    } as Record<string, string>
  },

  /** For a folder in Nextcloud that is on a disk of this server */
  fromDisk: {
    title: 'Is this folder on this server too?',
    help: 'Then the gallery can read the photos from the disk instead of fetching each one from Nextcloud, which is much faster. They keep their albums, tags, favourites and people.',
    choose: 'Read it from the disk',
    on: 'The gallery reads this folder from the disk',
    onHelp: (root: string, path: string) =>
      `It finds the files in “${path === '/' ? root : root + path}” on this server, and changes them through Nextcloud. It still fetches from Nextcloud what is missing or different there.`,
    change: 'Change this',
    stop: 'Fetch photos from Nextcloud again',
    question: (folder: string) => `Where on this server is “${folder}”?`,
    where: 'Place',
    whereHelp: 'Open the folder in which Nextcloud keeps these files. The gallery compares up to a thousand of them, and nothing changes yet.',
    compare: (folder: string) => `Compare with “${folder}”`,
    comparing: 'Comparing…',
    sure: (folder: string) => `Read “${folder}” from the disk?`,
    same: (looked: number) => `The gallery has compared ${many('one file', 'files')(looked)}, and all are the same.`,
    mostly: (looked: number, others: number) =>
      `The gallery has compared ${many('one file', 'files')(looked)}. ${others === 1 ? 'One is' : `${number(others)} are`} missing or different on the disk.`,
    ways: 'How should the gallery change these files?',
    through: 'Through Nextcloud (recommended)',
    throughHelp: 'Nextcloud notices each change, so shares, favourites and its trash go on working. What is missing or different on the disk still comes from Nextcloud. You can switch back at any time.',
    without: 'On the disk',
    withoutHelp: 'The gallery no longer needs Nextcloud for this folder. New photos appear within seconds, also while Nextcloud is off. But a photo that you move here is a new file for Nextcloud, without its shares and favourites.',
    means: [
      'The gallery shows what is on the disk. It goes through the whole folder once. Until then you see all photos, but some cannot be opened in full size.',
      'It only looks at first. If you want to rename, move or delete photos from here again, you can allow it afterwards, and it tells Nextcloud of each change.',
      'It no longer sends photos from this folder to AI services until the owner of the library allows it.',
      'You cannot switch back. You could only remove the folder and add it from Nextcloud again, and its photos would be new ones.'
    ],
    take: 'Read from the disk',
    changing: 'Changing over…',
    done: 'The gallery reads this folder from the disk now.',
    problem: 'This could not be finished. Load the page again to see what has changed, and then try again.',
    problems: {
      not_the_same: 'This is another folder, or Nextcloud encrypts its files. Too many of them are missing or different.',
      nothing_to_compare: 'The gallery knows no photo in this folder yet, so it has nothing to compare. Try again when the first ones are here.',
      still_busy: 'The gallery is still moving, deleting or uploading something in this folder. Try again in a few minutes.',
      trash_not_empty: 'Some photos from this folder are in the trash. Restore them, or empty the trash in Nextcloud, and try again after the gallery has looked through the folder.',
      unusable_names: 'Some names in this folder contain a character that the gallery cannot use on a disk, such as “\\”. Rename these files or folders in Nextcloud first.',
      source_conflict: 'This library already has this folder, one inside it or one around it from the disk.'
    } as Record<string, string>
  },

  /** For a folder on the server that Nextcloud shows as well */
  tellNextcloud: {
    title: 'Does Nextcloud show this folder too?',
    help: 'Then choose it there. After each change, the gallery asks Nextcloud to look into it, so that the change soon appears there and in its apps. A photo that was moved is still a new file for Nextcloud, without its shares and favourites.',
    connectFirst: 'To choose it, connect your Nextcloud account first.',
    choose: 'Choose it in Nextcloud',
    another: 'Choose another folder',
    stop: 'Stop telling Nextcloud',
    question: (folder: string) => `Which folder in Nextcloud is “${folder}”?`,
    compares: 'The gallery first compares a few photos, so that a mistake is less likely.',
    account: 'Account',
    take: (folder: string) => `Take “${folder}”`,
    comparing: 'Comparing…',
    waits: 'Nextcloud hears of the next change.',
    worked: ({ day, time }: Moment) => `Nextcloud last heard of a change ${day ? `on ${day}` : 'today'} at ${time}.`,
    problem: 'This could not be saved. Try again.',
    other: 'Nextcloud could not be told of the last change.',
    problems: {
      not_the_same: 'This is another folder. The photos in it are different ones.',
      nothing_to_compare: 'The gallery knows no photo in this folder yet, so it has nothing to compare. Try again when the first ones are here.',
      may_not_change: 'The gallery only looks at this folder, so there is nothing to tell.',
      unreachable: 'Nextcloud does not answer at the moment.',
      password_refused: 'Nextcloud does not accept the connection any more. Connect the account again under My account.',
      off: 'Nextcloud is switched off in the settings.',
      folder_missing: 'Nextcloud does not have this folder any more.',
      not_permitted: 'This account may not open the folder in Nextcloud.',
      old_names_stay:
        'Nextcloud sees what is new, but still shows files that are gone. If the folder is external storage there, set “Check for changes” to “Once every direct access” in its options. In the data folder of Nextcloud itself, only a scan helps.'
    } as Record<string, string>
  },

  /** The address that hears of every change */
  webhook: {
    help: 'After the gallery has changed files in folders on this server, it can send their names to an address of your choice. Other programs then know about it at once, for example a backup or a media server. The instructions for installing it show what a message looks like.',
    address: 'Address',
    addressHelp: 'It starts with https://, or with http:// if it is on this computer or in your own network.',
    secret: 'Secret',
    secretHelp: 'The gallery signs each message with it, so that the other program can tell that the message is genuine. Enter the same one there. You see it only until you leave this page.',
    keeps: 'Leave this empty to keep the present one.',
    make: 'Make up a secret',
    trying: 'Trying it…',
    stop: 'Stop sending',
    works: 'It works. The address has answered.',
    stopped: 'The gallery sends nothing any more.',
    worked: ({ day, time }: Moment) => `The address last answered ${day ? `on ${day}` : 'today'} at ${time}.`,
    again: 'The address is saved, and the gallery tries again with the next change.',
    loadProblem: 'The setting could not be loaded. Reload the page to try again.',
    problem: 'The setting could not be saved. Try again.',
    other: 'The last message did not arrive.',
    refused: {
      invalid_address: 'This address cannot be used. Enter it in full, starting with https://',
      invalid_secret: 'The secret needs 16 to 256 characters. A new address also needs it entered again.'
    } as Record<string, string>,
    problems: {
      unreachable: 'Nothing answers at this address.',
      certificate: 'The address has no valid certificate.',
      not_encrypted: 'This address is outside your own network, so it needs https://. Otherwise, others on the way could read the names of your files.',
      redirected: 'The address sends the gallery on to another one. Enter that one.',
      refused: 'The address answers with an error. Perhaps the secret there is a different one.'
    } as Record<string, string>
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

  libraries: {
    title: 'Libraries',
    help: 'The photos in a library are for the people who have access to it. Somebody who wants to keep photos to themselves needs one of their own.',
    add: 'Add a library',
    name: 'Name of the library',
    owner: 'Belongs to',
    own: 'With a library of their own',
    ownHelp: 'Nobody else sees the photos in it until an administrator gives them access.',
    added: (library: string) => `${library} is there now.`,
    taken: 'Another library has this name.',
    addProblem: 'The library could not be added. Try again.',
    renamed: 'The name was changed.',
    renameProblem: 'The name could not be changed. Try again.'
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
    notEncrypted: 'With http://, others in your network could read what the gallery and Nextcloud send each other, also passwords. Use https:// if your server has it.',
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
      nextcloud_not_encrypted: 'An address with http:// only works in your own network. Tick the box above, or use https://.',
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
    quality: 'How good they look',
    qualities: {
      compact: { name: 'Smaller files', help: 'They look good. At full size, fine wool or grass can be a little softer than in the original.' },
      balanced: { name: 'Balanced', help: 'Most people see no difference from the original, not even at full size.' },
      fine: { name: 'Finest', help: 'For large screens and a close look. The files are larger.' }
    } as Record<string, { name: string; help: string }>,
    /** For those who want to say it exactly. */
    own: {
      open: 'Advanced',
      name: 'A number of your own',
      help: 'It goes to the program that writes the large previews. The higher it is, the closer they come to the original, and the larger the files. The small pictures in the timeline never look worse than with “Balanced”.',
      number: 'Number for the quality',
      named: (value: number) => `Quality ${value}`,
      score: (points: number) => `That is a score of about ${points}.`,
      /** The size comes with its unit, such as "640 kB". */
      each: (size: string) => `A large preview takes about ${size}.`,
      unmeasured: 'No score was measured this far out. Compare it on a photo to see how it looks.',
      /** The numbers behind the three names, in their order. */
      behind: ([compact, balanced, fine]: number[], format: string) => `For ${format}, “Smaller files” stands for ${compact}, “Balanced” for ${balanced} and “Finest” for ${fine}.`
    },
    format: 'What kind of file',
    formats: {
      jpeg: { name: 'JPEG', help: 'Every browser and every program can show it.' },
      jxl: { name: 'JPEG XL', help: 'Smaller files of the same quality. Edge and the browser on Samsung phones cannot show them yet, so the gallery converts each picture for these, which takes a moment longer.' }
    } as Record<string, { name: string; help: string }>,
    inAdvance: 'Make the large previews in advance',
    inAdvanceHelp: 'Every photo then opens at once, for the price of more disk space. Without this, the large preview is made when somebody opens the photo for the first time.',
    /** What a choice costs and brings. The sizes and times come with their units. */
    meaning: {
      title: (count: number) => (count === 1 ? 'For your photo' : `For your ${number(count)} photos`),
      space: 'Disk space',
      about: (amount: string) => `about ${amount}`,
      difference: (amount: string, less: boolean) => `, ${amount} ${less ? 'less' : 'more'} than now`,
      time: 'Making all of them',
      duration: (time?: string) => (time ? `about ${time}` : 'less than two minutes'),
      opens: 'Opening a photo',
      opening: (time: string, first?: string) => (first ? `${time}, the first time ${first}` : time),
      tooLarge: (free: string) => `Only ${free} are free where the previews are kept.`,
      measured: 'From the previews that this gallery has made so far. Opening is for a line with 20 Mbit/s.',
      estimated: 'An estimate, until the gallery has made some previews itself. Opening is for a line with 20 Mbit/s.'
    },
    compare: {
      open: 'Compare them on a photo',
      title: 'One photo in two qualities',
      arrangement: 'Arrangement',
      line: 'With a line',
      beside: 'Side by side',
      size: 'Size',
      whole: 'Whole photo',
      part: 'The photo in both qualities',
      divider: 'Line between the two pictures',
      left: 'Picture on the left',
      right: 'Picture on the right',
      original: 'Original',
      name: (quality: string, format: string) => `${quality}, ${format}`,
      option: (quality: string, size: string) => `${quality}, ${size}`,
      use: 'Use this one',
      another: 'Take another photo',
      making: 'Making the pictures…',
      noPhotos: 'There is no photo here yet.',
      busy: 'Somebody else is comparing at the moment. Try again shortly.',
      problem: 'The pictures could not be made. Try again.'
    },
    /** For those who want to know what the names stand for. */
    behind: {
      quality: 'what the three qualities mean',
      score: 'SSIMULACRA 2 is a measure of how close a picture comes to its original. It follows the judgement of many people and ends at 100. At 70, hardly anybody notices a fault without the original beside it. At 80, most people see no difference even then, and at 90 not even when the two pictures alternate.',
      average: 'With 37 photos, the large previews had these scores on average. The other numbers are the settings for the programs that write the files. Noisy photos come out a few points lower. The small pictures in the timeline always have at least 75.',
      name: 'Choice',
      points: 'Score',
      format: 'why there are only two kinds of file',
      encoder: 'The JPEGs are written by jpegli, whose files are smaller than those of the usual programs.',
      others: 'Four kinds of file were measured at the same score. JPEG XL took 20 percent less space than JPEG and 14 percent more time. AVIF took 14 percent less space, but more than four times as long. WebP files came out larger than the JPEGs. That is why neither of these two is here.'
    },
    /** Both come formatted, such as "60 GB". */
    inAdvanceSpace: (space: string, count: number) => (count === 1 ? `For your photo, that is about ${space} more.` : `For your ${number(count)} photos, that is about ${space} more.`),
    saved: 'Saved. The gallery makes new previews in this way.',
    others: (count: number) => `${many('One photo has', 'photos have')(count)} previews from another choice. They stay as they are until you have them made again.`,
    againOthers: 'Make these again',
    waiting: (count: number) => `${many('One photo is', 'photos are')(count)} waiting for previews.`,
    ready: 'All previews are ready.',
    failed: (count: number) => `${many('One photo', 'photos')(count)} could not be read.`,
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    again: 'Make all previews again',
    againHelp: 'Only useful when previews look wrong, or when an update improves them. The present ones stay until the new ones are ready.',
    /** Both are sizes, such as "15 GB". */
    againSpace: (needed: string, free: string) => `The files from before stay on the disk for another week, so this takes about ${needed} more for a while. Only ${free} are free.`,
    againProblem: 'The previews could not be ordered. Try again.',
    loadProblem: 'The previews setting could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  },

  faceSettings: {
    question: 'Should the gallery look for faces?',
    help: 'It puts the faces of one person together, and on the page “People” you say who they are. This happens on your own server, and no photo or face leaves it. Everybody who sees a photo then also sees the names of the people in it.',
    choices: {
      off: { title: 'No', help: 'Faces that it has found before stay until you delete them.' },
      sface: { title: 'Yes, with the built-in model', help: 'It is there at once, for every use. When years lie between the photos of a person, it often takes them for several people.' },
      buffalo_l: { title: 'Yes, with a stronger model', help: 'In a test with family photos, it recognised twice as many faces, and four times as many when ten years or more lay between the photos. It has to be downloaded and has terms of its own.' }
    },
    termsTitle: 'The stronger model has terms of its own.',
    terms: 'It is called buffalo_l. Its makers at InsightFace allow it “for non-commercial research purposes only”, so the gallery does not bring it along. Whether that fits what you do here is for you to decide.',
    readTerms: 'Read the terms',
    size: (megabytes: number) => `The gallery gets it from GitHub once, ${number(megabytes)} MB. You can go back to the built-in model at any time.`,
    accept: 'Accept and download',
    meanwhile: 'Until it is ready, the built-in one is at work.',
    learning: {
      buffalo_l: (count: number) => `The stronger model still has to look at the faces in ${count === 1 ? 'one photo' : `${number(count)} photos`}. Until then, the built-in one is at work. The names that you have given stay.`,
      sface: (count: number) => `The built-in model still has to look at the faces in ${count === 1 ? 'one photo' : `${number(count)} photos`}. Until then, the stronger one is at work. The names that you have given stay.`
    },
    almost: 'The new model has looked at all faces and takes over in a few minutes.',
    notAll: 'The new model could not look at all faces. If only very few are missing, it takes over in a few minutes. Otherwise, the one from before stays at work until you have tried again.',
    waiting: (count: number) => `${many('One photo is', 'photos are')(count)} still to be searched. You can go on using the gallery meanwhile.`,
    ready: 'All photos have been searched.',
    faces: (count: number) => `${many('One face', 'faces')(count)} found.`,
    kept: (count: number) => `${many('One face', 'faces')(count)} from before ${count === 1 ? 'is' : 'are'} still stored.`,
    failed: (count: number) => `${many('One photo', 'photos')(count)} could not be searched.`,
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    remove: 'Delete everything about faces',
    removeQuestion: 'Delete everything about faces?',
    removeHelp: 'This deletes the faces, the names of the people and what you have said about them, and the gallery stops looking for faces. Your photos stay as they are. Nobody can undo this.',
    removeMarked: (count: number) => `${count === 1 ? 'One of the faces was' : `${number(count)} of the faces were`} marked by hand. The gallery will not find ${count === 1 ? 'it' : 'them'} again by itself.`,
    removeAnswer: 'Delete',
    removeProblem: 'The faces could not be deleted. Try again.',
    loadProblem: 'The setting for faces could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  },

  importSettings: {
    question: 'How should new photos come in?',
    pace: 'How much of the computer it may take',
    paces: {
      full: { name: 'As much as it has', help: (photos: number) => `The first import is over soonest. ${number(photos)} photos at a time on this computer.` },
      background: { name: 'Only a part of it', help: (photos: number) => `For a computer that has other things to do as well. ${photos === 1 ? 'One photo' : `${number(photos)} photos`} at a time, and photos that somebody opens still come first.` }
    } as Record<string, { name: string; help: (photos: number) => string }>,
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
    connect: 'Choose one',
    find: 'Find photos by what they show',
    findHelp: 'You can then search for “children on a beach”, without tags or names.',
    modelLooks: (model: string) => `${model} looks at every photo for this, and at new ones as they arrive.`,
    paused: 'New photos are waiting, because the person who switched this on no longer manages the library.',
    switchOn: 'Switch it on again',
    switchOnProblem: 'The search could not be switched on. Try again.',
    noAnswer: (model: string) => `${model} does not answer at the moment.`,
    fetching: (model: string) => `${model} is still on its way to this computer. It begins with the photos as soon as it is here.`,
    ready: (count: number) => `${many('One photo', 'photos')(count)} can be found.`,
    waiting: (count: number) => `${many('One photo is', 'photos are')(count)} waiting.`,
    failed: (count: number) => `${many('One photo has', 'photos have')(count)} failed.`,
    retryProblem: 'The photos could not be tried again. Wait a moment and repeat it.',
    which: (model: string) => `Which photos may ${model} have?`,
    whichNext: (model: string) => `The gallery is changing to ${model}. Which photos may it have?`,
    whichHelp: 'It does not belong to the gallery. It gets a smaller copy of each photo, and the text of every search.',
    whichHelpBoth: 'It does not belong to the gallery. It gets a smaller copy of each photo, and the text of every search. It may also describe the photos if somebody asks for that, and can then get their dates, places, folders and tags as well.',
    forbidden: 'You cannot decide this. Your role in the library, or the folder, may have changed. Reload the page.',
    modelChanged: 'The gallery uses another model by now. Reload the page.',
    loadProblem: 'The search settings could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  },

  /** Which photos a provider outside the gallery may have */
  approvals: {
    title: (library: string) => `AI services in ${library}`,
    ownTitle: (library: string) => `Your folders in ${library} and AI services`,
    ownHelp: 'It does not belong to the gallery. It gets a smaller copy of the photos, so that people can look for what they show, or have them described. For a description, it can get their dates, places, folders and tags as well.',
    which: (provider: string) => `Which photos may ${provider} have?`,
    help: 'It does not belong to the gallery. It gets a smaller copy of the photos that somebody wants it to describe, and can get their dates, places, folders and tags as well.',
    looksHelp: 'It does not belong to the gallery. When somebody lets it look more closely at the results of a search, it gets a small copy of the best photos and the text of the search.',
    uploaded: 'Uploaded photos',
    otherFolder: 'A folder of somebody else',
    serverFolder: 'Folder on the server',
    accountFolder: (account: string, folder?: string) => `${account}, ${folder ? `folder ${folder}` : 'all files'}`,
    ownerDecides: 'Only the person whose folder it is can decide this.',
    managerDecides: 'Only an owner or manager of the library can decide this.',
    outdated: 'Something has changed since you allowed it. Confirm it again.',
    forbidden: 'You cannot decide this. Your role in the library, or the folder, may have changed. Reload the page.',
    gone: 'This provider is no longer connected. Reload the page.',
    loadProblem: 'What providers may have could not be loaded. Reload the page to try again.',
    problem: 'The choice could not be saved. Try again.'
  },

  /** AI providers */
  ai: {
    help: 'With a model you can search for what photos show, and have them described and tagged. The gallery works without one.',
    loadProblem: 'The AI providers could not be loaded. Reload the page to try again.',
    states: { ready: 'Ready', checking: 'Being checked', unavailable: 'Not available' },
    forSearch: (model: string) => `${model}, for search`,
    forDescriptions: (model: string) => `${model}, for descriptions`,
    forLooking: (model: string) => `${model}, for a second look at the results of a search`,
    describesToo: 'It can also describe photos.',
    check: 'Check again',
    checking: 'Checking…',
    checkProblem: 'The provider could not be checked. Try again.',
    works: (provider: string) => `${provider} works.`,
    change: 'Change',
    changeProblem: 'The change could not be saved. Try again.',
    testing: 'Testing the connection…',
    testingSpeed: 'Testing the connection and the speed…',
    /** What a test with generated pictures has shown. The times are such as "40 seconds" or "7 hours". */
    speed: {
      looks: (perSecond: number, photos: number, time: string) => `It looks at ${pace(perSecond)}. That makes about ${number(photos)} in ${time}.`,
      search: (perSecond: number, time?: string) => `It looks at ${pace(perSecond)}${time ? `, so about ${time} for all of the gallery` : ''}.`,
      loading: (time: string) => `It needs about ${time} more when it has to be started first.`,
      unknown: 'How fast it is could not be tested. Nobody can choose it in a search before that is known.',
      test: 'Test the speed',
      testing: 'Testing the speed…',
      problem: 'The speed could not be tested. Try again.'
    },
    remove: 'Remove',
    removeQuestion: (provider: string) => `Remove ${provider}?`,
    removeHelp: 'You can connect it again later.',
    removeSearchHelp: 'Nobody can search by meaning until you connect it again or choose another model.',
    removeProblem: 'The provider could not be removed. Try again.',
    removed: (provider: string) => `${provider} has been removed.`,

    another: 'Connect another provider',
    why: 'To have photos described, or to search with another model, connect one of your own or a service on the internet.',
    connectTitle: 'Connect a provider',
    connect: 'Connect',
    connectProblem: 'The provider could not be connected. Try again.',
    connected: (provider: string) => `${provider} is connected. It has only seen test pictures so far: you choose which photos it gets.`,
    choices: {
      describing: ['A model that describes photos', 'Any model that sees pictures and has an OpenAI-compatible interface: at home with Ollama, llama.cpp, LM Studio or vLLM, or from a service on the internet.'],
      google: ['Google Cloud', 'Gemini through Vertex AI, for search, descriptions and tags. Google charges for it and receives the photos that you let it have.'],
      looking: ['A model for a second look', 'It looks more closely at the best results of a search and puts them in a better order. A small model on a graphics card does that in seconds, also on another computer, with llama.cpp or vLLM.'],
      search: ['Another model for search', 'Any model that turns pictures into vectors, behind llama.cpp or another server with an OpenAI-compatible interface.']
    } as Record<'describing' | 'google' | 'looking' | 'search', [string, string]>,
    name: 'Name',
    address: 'Address',
    lookingGuide: 'How to set one up',
    addressHelp: 'With its path, which is most often /v1.',
    model: 'Name of the model',
    itHas: (models: string) => `It has ${models}.`,
    interface: 'Interface',
    key: 'Key, if it needs one',
    newKey: 'New key',
    keepKey: 'Leave empty to keep the present one',
    keyFile: 'Key file of a service account',
    keyFileHelp: 'A JSON file from the Google Cloud console. It is stored encrypted and never shown again.',
    more: 'More settings',
    atOnce: 'Photos at once',
    atOnceHelp: 'One is right for most computers at home. A rented service can take more, up to 16.',
    lookAtOnceHelp: 'With a few at once, a graphics card never has to wait for the next one. Up to 16.',
    wait: 'Longest wait for an answer, in seconds',
    waitHelp: 'A computer without a graphics card can need many minutes for a photo.',
    tokens: 'Longest answer, in tokens',
    tokensHelp: 'A model that thinks first may need more. Take less if the service says that this is too much for its model.',
    extra: 'Extra fields in every request, as JSON',
    extraHelp: 'Some models think for a long time first, which seldom makes a description better. For many of them, this switches it off:',
    extraProblem: 'The extra fields have to be a JSON object, in curly brackets.',

    problems: {
      invalid_provider: 'Something about this is not right. The address has to start with https:// or http://, without anything after a question mark.',
      provider_already_connected: 'This model is already connected.',
      provider_unreachable: 'Nothing answers at this address. Check the spelling, and whether the service is running.',
      provider_wrong_address: 'Something answers at this address, but it is not the model. Often the path is missing, such as /v1.',
      provider_certificate: 'The service has no valid certificate for this address.',
      provider_insecure_address: 'This address leads to the internet without encryption. Use one that starts with https://',
      provider_rejected_key: 'The provider does not accept this key.',
      provider_model_not_found: 'The provider has no model with this name.',
      provider_no_images: 'This model answers, but it cannot see pictures.',
      provider_unusable_answers: 'This model answers, but not in a form that the gallery can use. A larger model may do better, or one that does not think first.',
      provider_model_changed: 'A different model answers under this name now. If you entered the model yourself, save the provider again to use it. Otherwise put the former model back, or connect another one.',
      provider_changed: 'Somebody else has just changed this provider. Reload the page to see how it is now.',
      provider_not_found: 'This provider is no longer connected. Reload the page.',
      provider_failed: 'The provider answered with an error. Try again later.',
      credential_required: 'Enter the key again. It is only ever sent to the address it was saved for.'
    } as Record<string, string>,

    searchTitle: 'Which model should search use?',
    former: 'The former model',
    inUse: (model: string) => `${model}, in use now`,
    changing: (model: string, { ready, waiting, failed }: { ready: number; waiting: number; failed: number }) =>
      `${model} is looking at the photos: ${number(ready)} done, ${number(waiting)} to go${failed ? `, ${number(failed)} failed` : ''}.`,
    until: (model: string) => `Until it knows them all, ${model} answers searches.`,
    toAllow: (libraries: number) =>
      `${libraries === 1 ? 'One library has' : `${number(libraries)} libraries have`} not allowed it to have photos yet. Until that is done, or search is switched off there, the model does not change.`,
    changeModel: 'Change the model',
    stay: (model: string) => `Stay with ${model}`,
    searchProblem: 'The model could not be changed. Try again.',

    toSearch: 'Search settings of the libraries',
    toDescriptions: 'Have photos described',

    /** The model for search that the gallery runs itself */
    own: {
      title: 'Find photos by what they show',
      help: 'Look for “children on a beach”, without tags or names. For this, a model called SigLIP 2 looks at every photo once. It works on this computer, and no photo leaves it.',
      which: 'In which libraries?',
      noLibrary: 'You do not manage a library yourself. The owner or a manager switches the search on there afterwards.',
      size: (megabytes: number) => `The gallery gets the model from GitHub once, ${number(megabytes)} MB.`,
      time: (photos: number, time?: string) =>
        time ? `Looking at ${photos === 1 ? 'one photo' : `${number(photos)} photos`} takes about ${time}, in the background and the newest first.` : '',
      other: (model: string) => `Searches go on with ${model} until you choose this model here.`,
      start: 'Set up this search',
      starting: 'Setting it up…',
      startProblem: 'The model could not be set up. Try again.',
      libraryProblem: 'You do not manage one of these libraries any more. Reload the page.',
      loadProblem: 'Whether the gallery has a model of its own could not be loaded. Reload the page to try again.',
      onTheWay: (here: number, all: number) => `The model is on its way: ${number(here)} of ${number(all)} MB are here.`,
      goesOn: 'Then it looks at your photos. You can close this page, the gallery carries on without it.',
      progress: 'How much of the model is here',
      stop: 'Stop',
      ready: 'SigLIP 2 looks at your photos for this. It works on this computer, and no photo leaves it.',
      here: 'On this computer',
      removeQuestion: 'Remove SigLIP 2?',
      removeHelp: 'What it knows about your photos stays, in case you get it again.',
      removeProblem: 'The model could not be removed. Try again.',
      problems: {
        no_connection: 'The gallery does not reach GitHub at the moment, where the model is. It tries again by itself.',
        no_room: 'There is not enough space for the model on the disk of the gallery.',
        damaged: 'The model has arrived damaged. Try again.',
        not_possible: 'This model does not run on this computer. You can connect another one below.',
        not_saved: 'The gallery cannot save the model. Its folder for models has to be writable, and the log of the server says more.'
      } as Record<string, string>
    }
  }
};
