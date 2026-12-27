const count = (photos: number) => (photos === 1 ? '1 photo' : `${photos.toLocaleString('en-GB')} photos`);

/**
 * The words of the interface. Another language is one more file of the same shape, so a missing text does not compile.
 * Texts with a number in them are functions, because every language counts differently.
 */
export const en = {
  gallery: 'Carlina Gallery',

  common: {
    /** For an address that leads nowhere, and for faults of the gallery itself */
    nowhere: 'There is no such page',
    nowhereHelp: 'The address may have a mistake in it, or the page is gone.',
    fault: 'Something in the gallery went wrong',
    faultHelp: 'Your photos are safe. Load the page again, and tell whoever looks after the gallery if it happens once more.',
    loadAgain: 'Load the page again',
    toPhotos: 'Back to the photos',
    cancel: 'Cancel',
    close: 'Close',
    save: 'Save',
    undo: 'Undo',
    open: 'Open',
    tryAgain: 'Try again',
    saving: 'Saving…',
    loading: 'Loading…',
    loadProblem: 'This could not be loaded.',
    tryingAgain: 'This could not be loaded. The gallery tries again by itself.',
    saveProblem: 'This could not be saved. Try again.'
  },

  pages: {
    main: 'Main',
    photos: 'Photos',
    favourites: 'Favourites',
    albums: 'Albums',
    folders: 'Folders',
    places: 'Places',
    trash: 'Trash'
  },

  photos: {
    /** Of the photos without a date */
    undated: 'Without a date',
    undatedShort: 'No date',
    alt: (when: string, place?: string) => (place ? `Photo, ${when}, ${place}` : `Photo, ${when}`),
    timeline: 'Place in the timeline',
    count,
    none: 'There are no photos yet',
    noneHelp: 'Photos appear here as soon as the gallery knows a folder with some.',
    addFolder: 'Add a folder with photos',
    noFavourites: 'No favourites yet',
    noFavouritesHelp: 'Mark a photo with the heart, and it appears here.',
    noTrash: 'The trash is empty',
    noTrashHelp: 'Photos that somebody moves to the trash wait here, and can be restored.',
    trashHelp: 'You can restore these photos. The latest deletion comes first.',
    trashNextcloud: 'Nextcloud empties its own trash after a while, usually after 30 days. The gallery cannot bring back what is gone there.',
    problem: 'The photos could not be loaded. The gallery tries again by itself.',
    noMeaning: 'The gallery cannot find photos by what they show right now. It tries again by itself.'
  },

  photo: {
    title: 'Photo',
    close: 'Back to the photos',
    previous: 'Previous photo',
    next: 'Next photo',
    enlarge: 'Enlarge',
    fit: 'Show the whole photo',
    download: 'Download the original',
    details: 'Details',
    gone: 'This photo is not here',
    goneHelp: 'It may have been moved to the trash, or you may not be allowed to see it.',
    failed: 'There is no picture of this photo, because its file could not be read.',
    preparing: 'The picture is being made…',
    sharper: (done: number) => (done > 0 ? `Loading every detail, ${done}%` : 'Loading every detail…'),
    notSharper: 'More detail is not available for this photo.',

    date: 'Date',
    place: 'Place',
    camera: 'Camera',
    file: 'File',
    albums: 'Albums',
    tags: 'Tags',
    addedBy: 'Added by',
    noDate: 'No date',
    byHand: 'Set by hand',
    change: 'Change',
    changeDate: 'Change the date',
    changePlace: 'Change the place',
    changeTags: 'Change the tags',
    addTags: 'Add tags',
    noPlace: 'No place',
    caption: 'Caption',
    addCaption: 'Add a caption',
    changeCaption: 'Change the caption',
    rating: 'Rating',
    stars: (stars: number) => (stars === 1 ? '1 star' : `${stars} stars`),
    size: (width: number, height: number) => `${width} × ${height}`,
    description: 'Description by AI'
  },

  /** What a model has found in a photo */
  seen: {
    landmarks: 'Landmarks',
    remove: 'Remove',
    removeName: (name: string) => `Remove ${name}`,
    text: 'Text in the photo',
    changeText: 'Change the text in the photo',
    by: (model: string, day: string) => `${model}, ${day}`
  },

  account: {
    menu: 'Your account',
    settings: 'Settings',
    appearance: 'Appearance',
    system: 'System',
    light: 'Light',
    dark: 'Dark',
    signOut: 'Sign out',
    signOutProblem: 'You are still signed in, because the server did not answer. Try again.'
  },

  welcome: {
    opening: 'Opening your gallery…',
    unreachable: 'The gallery does not answer',
    unreachableHelp: 'Check your connection. This page tries again by itself.',
    signIn: 'Sign in',
    signingIn: 'Signing in…',
    expired: 'You have been signed out. Sign in to go on where you were.',
    username: 'Username',
    password: 'Password',
    wrongPassword: 'The username or the password is wrong. After several wrong ones, wait a minute before you try again.',
    signInProblem: 'Signing in did not work. Try again in a moment.',
    withNextcloud: 'Sign in with Nextcloud',

    setUp: 'Set up your gallery',
    setUpHelp: 'Create your account first. It manages the photo folders, the settings and the accounts of other people.',
    yourName: 'Your name',
    usernameHelp: 'Letters without accents, digits, dots, hyphens and underscores',
    newPassword: 'Password',
    newPasswordHelp: 'At least 12 characters',
    repeatPassword: 'Repeat the password',
    differentPasswords: 'The two passwords are different.',
    invalidAccount: 'Check the name, the username and the password.',
    createProblem: 'The account could not be created. Try again.',
    creating: 'Creating your account…',
    create: 'Create account',

    firstLibrary: 'Name your library',
    firstLibraryHelp: 'It holds your photos. You can invite other people to it later.',
    libraryName: 'Name of the library',
    libraryNameSuggestion: 'Our photos',
    createLibrary: 'Create library',
    creatingLibrary: 'Creating your library…',
    libraryProblem: 'The library could not be created. Try again.',
    libraryTaken: 'There is a library already. Give yourself access to it in the settings under “People”.',
    noLibrary: 'You have no library yet',
    noLibraryHelp: 'Ask the person who runs this gallery for access.'
  },

  /** Nextcloud asks for permission in a window of its own. */
  nextcloudWindow: {
    opening: 'Opening Nextcloud…',
    waiting: 'Waiting for Nextcloud…',
    goOn: 'Go on in the window of Nextcloud. This page continues by itself.',
    openYourself: 'Your browser has not opened the window.',
    link: 'Open Nextcloud',
    slow: 'Nextcloud does not answer at the moment. This page keeps waiting.',
    notConnected: 'This Nextcloud account does not belong to anyone here yet. Sign in with your password, and connect it in the settings under “My account”.',
    expired: 'That took too long. Start again.',
    taken: 'This Nextcloud account is already connected to another person.',
    tooMany: 'There were too many attempts. Wait a minute, then try again.',
    problem: 'That did not work. Try again.'
  },

  settings: {
    title: 'Settings',
    back: 'All settings',
    notAvailable: 'This page is not available for your account.',
    account: 'My account',
    programs: 'Connected programs',
    folders: 'Folders with photos',
    library: 'Library',
    tags: 'Tags',
    people: 'People',
    ai: 'AI providers',
    nextcloud: 'Nextcloud',
    map: 'Map',
    importing: 'Importing',
    previews: 'Previews'
  },

  /** What a person may do in a library, from most to least. */
  roles: {
    owner: 'Owner: may do everything',
    manager: 'May manage the library',
    contributor: 'May add photos',
    viewer: 'May look',
    none: 'No access'
  },
  roleHelp: {
    owner: 'Also decides who can see the library and which services may look at its photos.',
    manager: 'Adds photos, and corrects or deletes any photo of the library.',
    contributor: 'Adds photos, gives tags to all of them, and corrects or deletes those they have added themselves.',
    viewer: 'Looks at all photos, with favourites and stars of their own.',
    none: ''
  },
  precision: { exact: 'Exact places', coarse: 'Rough places', hidden: 'No places' },

  myAccount: {
    username: 'Username',
    administrator: 'Administrator of this gallery',
    nextcloud: 'Nextcloud',
    nextcloudHelp: 'With a connected account you can sign in through Nextcloud and add folders from it.',
    connect: 'Connect Nextcloud',
    connected: (name: string) => `${name} is connected.`,
    connectProblem: 'Nextcloud did not say which account it is. Try again.',
    disconnect: 'Disconnect',
    disconnectQuestion: (name: string) => `Disconnect ${name}?`,
    disconnectHelp: 'Its folders leave the gallery. The files in Nextcloud stay as they are.',
    disconnected: 'The account is disconnected.',
    disconnectedLater: 'The account is disconnected. Its password in Nextcloud is deleted as soon as Nextcloud answers.',
    disconnectProblem: 'Nextcloud could not be disconnected. Try again.'
  },

  password: {
    title: 'Password',
    present: 'Present password',
    next: 'New password',
    again: 'Repeat the new password',
    change: 'Change password',
    changed: 'Your password is changed. Your other devices are signed out.',
    wrong: 'The present password is wrong. After several wrong ones, wait a minute before you try again.',
    unsuitable: 'Choose a password with at least 12 and at most 300 characters.',
    problem: 'The password could not be changed. Try again.'
  },

  devices: {
    title: 'Where you are signed in',
    help: 'Sign out a device that you have lost or do not use any more. All others are also signed out when you change your password.',
    browserOn: (browser: string, system: string) => `${browser} on ${system}`,
    unknown: 'Unknown device',
    current: 'This device',
    lastSeen: (time: string) => `Last used ${time}`,
    signOutOf: (device: string) => `Sign out ${device}`,
    signOutOthers: 'Sign out everywhere else',
    problem: 'The device could not be signed out. Try again.'
  },

  /** Assistants and other programs that work with the gallery in the name of a person */
  programs: {
    help: 'Let an assistant such as Claude, or a program of your own, work with the gallery in your name. It can never do more than you can.',
    connect: 'Connect a program',
    name: 'Name',
    nameHelp: 'So that you recognise it later, for example “Claude on my laptop”.',
    may: 'What may it do?',
    choices: {
      look: ['Look', 'Find photos, see them and read their details. It changes nothing.'],
      describe: ['Describe photos', 'Write descriptions and tags for the photos that are waiting for them. It sees no others.'],
      organise: ['Organise', 'Look, and also change favourites, tags, albums, dates and places, and choose photos to be described.'],
      everything: ['Everything', 'Also upload photos, move them to the trash, and change folders and settings. It can never delete a photo for good or see a password.'],
      own: ['Choose yourself', 'Tick what it may do.']
    },
    scopes: {
      view: 'Find photos and read their details',
      pictures: 'See the photos',
      originals: 'Download the originals',
      organise: 'Change favourites, stars, captions, tags and albums',
      correct: 'Change dates and places',
      files: 'Upload photos, move them to the trash and restore them',
      taglist: 'Create, rename and merge tags',
      describe: 'Describe the photos that are waiting for it',
      queue: 'Choose photos to be described',
      'import.read': 'See the folders with photos and how they are doing',
      import: 'Add, change and remove folders with photos',
      'admin.read': 'Read the settings of the gallery',
      admin: 'Change settings, libraries and who has access'
    },
    long: 'For how long?',
    days: (days: number) => (days >= 365 ? 'One year' : `${days} days`),
    create: 'Connect',
    creating: 'Connecting…',
    createProblem: 'The program could not be connected. Try again.',
    ready: (name: string) => `Connect ${name}`,
    once: 'This key is shown only now. Whoever has it can do what you have just allowed, so keep it like a password.',
    unprotected: 'You have opened the gallery without encryption (http). Others in the same network could read the key. Open it with https first if you can.',
    clients: { claude: 'Claude Code', opencode: 'opencode', codex: 'Codex', other: 'Another program' },
    client: 'Which program is it?',
    run: 'Run this once in a terminal:',
    file: (file: string) => `Add this to ${file}:`,
    address: 'Address',
    key: 'Key',
    other: 'The program needs an address and a key. It sends the key in the header “Authorization”, after the word “Bearer”.',
    copy: 'Copy',
    copied: 'Copied',
    finished: 'Done',
    never: 'Not used yet',
    used: (time: string, client?: string) => (client ? `Last used ${time} by ${client}` : `Last used ${time}`),
    ends: (day: string) => `Works until ${day}`,
    ended: (day: string) => `Worked until ${day}`,
    disconnect: 'Disconnect',
    disconnectOf: (name: string) => `Disconnect ${name}`,
    disconnectNow: 'Disconnect now',
    disconnectProblem: 'The program could not be disconnected. Try again.',
    history: 'What programs have done',
    nothing: 'Nothing has been changed by a program yet.',
    by: (program: string, time: string) => `${program}, ${time}`,
    more: 'Show earlier ones',
    undone: 'Undone',
    notUndone: 'This could not be undone, because something has changed again since then.',
    /** What happened to something that is not a photo */
    deed: (about: 'album' | 'tag' | 'file' | 'setting' | 'description', what: 'created' | 'changed' | 'deleted', name: string) =>
      ({ album: 'Album', tag: 'Tag', file: 'File', setting: 'Setting', description: 'Descriptions' })[about] + ` “${name}” ${what}`
  },

  people: {
    saved: (person: string) => `Saved. This is what ${person} may do from now on.`,
    add: 'Add a person',
    name: 'Name',
    username: 'Username',
    email: 'Email, if you like',
    firstPassword: 'First password',
    firstPasswordHelp: 'At least 12 characters. Tell the person in a safe way.',
    administrator: 'Administrator',
    administratorHelp: 'May change the settings of the gallery and the accounts of other people.',
    access: (library: string) => `Access to ${library}`,
    places: (library: string) => `Places in ${library}`,
    you: 'this is you',
    isAdministrator: 'administrator',
    disabled: 'switched off',
    disable: 'Switch off this account',
    disableQuestion: (name: string) => `Switch off the account of ${name}?`,
    disableHelp: 'They are signed out at once and cannot sign in again. Their photos stay in the library.',
    disableProblem: 'The account could not be switched off. Try again.',
    enable: 'Switch on this account',
    enableHelp: 'Switched on again, it has its old password, but needs access to a library.',
    enableProblem: 'The account could not be switched on. Try again.',
    programs: 'May connect programs',
    programsHelp: 'Assistants and other programs then work with the gallery in the name of this person.',
    setPassword: 'Set a new password',
    newPassword: (name: string) => `New password for ${name}`,
    newPasswordHelp: 'At least 12 characters. They are signed out everywhere. Tell them in a safe way, and they can choose their own afterwards.',
    passwordSet: (name: string) => `${name} has a new password.`,
    passwordProblem: 'The password could not be set. Try again.',
    removeQuestion: (name: string, library: string) => `Take ${library} away from ${name}?`,
    removeHelp: 'Folders with photos that they have added to this library leave the gallery. The files stay as they are.',
    remove: 'Take access away',
    lastOwner: 'A library needs at least one owner. Choose another owner first.',
    accessProblem: 'The access could not be changed. Try again.',
    usernameTaken: 'This username is taken.',
    addProblem: 'The account could not be created. Try again.',
    adding: 'Creating…',
    added: (name: string) => `${name} can sign in now.`
  },

  tags: {
    help: 'Choose a tag to change it, or to add one below it. Photos keep their tags when a tag gets another name or place.',
    name: 'Name',
    parent: 'Belongs to',
    save: 'Save',
    saved: 'Saved.',
    retired: 'not offered any more',
    retire: 'Stop offering it',
    offerAgain: 'Offer it again',
    add: 'Add',
    addBelow: (name: string) => `New tag below ${name}`,
    earlier: 'Earlier versions',
    goBack: 'Go back to this',
    changedElsewhere: 'Somebody else has just changed the tags. This is the present list.',
    problem: 'The tags could not be changed. There may be one with this name already.'
  },

  folders: {
    kinds: { nextcloud: 'in Nextcloud', server: 'on the server' },
    path: 'Folders above',
    back: 'All folders',
    backTo: (folder: string) => `Back to ${folder}`,
    all: (photos: number) => `All in this folder and below it: ${count(photos)}`,
    gone: 'This folder is not here',
    goneHelp: 'It may have been moved or renamed, or there is no photo in it any more.'
  },

  folderChoice: {
    title: 'Choose folders',
    what: 'What the folders are chosen for',
    parts: { gallery: 'In the gallery', embedding: 'Search by meaning', visual_analysis: 'AI descriptions' },
    help: {
      gallery: 'Photos in folders without a tick stay out of the gallery. A new folder goes by the one it lies in.',
      embedding: 'Photos in folders without a tick are not found by what they show. They stay in the gallery.',
      visual_analysis: 'Photos in folders without a tick are not described by AI. They stay in the gallery, and descriptions they have already are kept.'
    },
    follow: 'All folders that are in the gallery',
    below: (folder: string) => `Folders in ${folder}`,
    empty: 'There are no folders in it.',
    more: 'Show more folders',
    tooMany: 'There are too many folders in it for a list.',
    unreachable: 'The folders cannot be reached at the moment.',
    byHand: 'A program has set finer rules here than ticks can show, for example for names of files. They stay until you choose folders yourself.',
    instead: 'Choose folders instead',
    leaveTitle: 'Take photos out of the gallery?',
    leave: (photos: number | null) =>
      `${photos === null ? 'The photos in folders without a tick' : count(photos)} will leave the gallery, for everybody. The files stay as they are. If you choose the folder again, the photos come back with their tags and albums.`,
    takeOut: 'Take them out',
    working: 'Carlina is going through the photos. Until it is done, everything stays as it was.',
    stop: 'Stop',
    stopped: 'Nothing was changed.',
    failed: 'The last change did not go through, so everything is as it was. Save it again.',
    saved: 'The folders are saved.',
    tooManyFolders: 'These are too many single folders. Tick a folder above them instead.',
    changedElsewhere: 'Somebody else has just changed the folders. This is how they are now.'
  },

  places: {
    show: (photos: number) => `Show ${count(photos)}`,
    group: (place: string | undefined, photos: number) => (place ? `${place}, ${count(photos)}` : count(photos)),
    none: 'These places could also be on a map.',
    noneHelp: 'There is a free one that needs no account.',
    noneHelpOthers: 'The owner of the gallery can choose one in the settings.',
    choose: 'Choose a map',
    more: (towns: number) => `and ${towns} more`,
    asList: 'As a list',
    onMap: 'On the map',
    nowhere: 'No photo has a place yet',
    nowhereHelp: 'Phones usually write down where a photo was taken. For other photos, choose them and give them a place.',
    noServer: 'The map does not answer. Your photos are still at their places.',
    notHere: 'This browser cannot show the map.',
    map: {
      'Map.Title': 'Map',
      'NavigationControl.ZoomIn': 'Closer',
      'NavigationControl.ZoomOut': 'Further away',
      'AttributionControl.ToggleAttribution': 'Who made this map'
    }
  },

  uploads: {
    button: 'Upload',
    title: 'Upload photos',
    some: (files: number) => `Upload ${files === 1 ? '1 file' : `${files} files`}`,
    where: 'Where to',
    whereHelp: 'To put them into another folder, open it under Folders and upload them there.',
    destination: (folder: string | undefined, library: string | undefined) =>
      `${folder ? `${folder}, in Nextcloud` : 'The gallery’s own storage'}${library ? ` (${library})` : ''}`,
    goesTo: (destination: string) => `They go to: ${destination}`,
    nowhere: 'There is no place yet to which you can upload photos.',
    choose: 'Choose photos',
    drop: 'You can also drop them on any page of the gallery.',
    start: 'Upload',
    letGo: 'Let go to upload',
    progress: 'Uploads',
    under: (done: number, all: number) => `${done} of ${count(all)} uploaded`,
    partly: (done: number, all: number) => `${done} of ${count(all)} uploaded, and the rest was not`,
    finished: (done: number) => `${count(done)} uploaded`,
    show: 'Show them',
    stop: 'Stop',
    problems: {
      exists: 'The folder already has a file with this name.',
      no_photo: 'The gallery cannot read this kind of file.',
      too_large: 'This file is larger than the gallery allows.',
      not_allowed: 'You cannot upload to this folder any more.',
      signed_out: 'Sign in again to upload it.',
      unknown: 'Something went wrong on the way.'
    }
  },

  search: {
    title: 'Search',
    placeholder: 'Places, tags, dates, folders',
    found: 'Suggestions',
    words: (text: string) => `Everything with “${text}”`,
    showing: (text: string) => `Photos that show “${text}”`,
    addedBy: (person: string) => `Added by ${person}`,
    addedOn: (day: string) => `Added on ${day}`,
    similar: 'Similar photos',
    quoted: (text: string) => `“${text}”`,
    remove: (label: string) => `Remove ${label}`,
    area: 'Part of the map',
    or: 'or',
    gone: 'No longer there',
    all: 'Choose all',
    keep: 'Keep as an album',
    none: 'No photo has all of this',
    noneHelp: 'Take one of the labels away to see more.',
    named: {
      raw: 'RAW files',
      'four-stars': 'Four stars or more',
      'five-stars': 'Five stars',
      'no-place': 'Without a place',
      recent: 'Added in the last 30 days'
    }
  },

  /** Doing something with one or several photos */
  actions: {
    chosen: 'Chosen photos',
    count: (photos: string) => `${photos} chosen`,
    clear: 'Choose nothing',
    all: (photos: string) => `Choose all ${photos}`,
    choose: (photo: string) => `Choose ${photo}`,
    chooseDay: (day: string) => `Choose ${day}`,
    favourite: 'Favourite',
    noFavourite: 'No longer a favourite',
    noFavouriteLong: 'Take out of the favourites',
    album: 'Album',
    albumLong: 'Add to an album',
    tags: 'Tags',
    tagsLong: 'Add or remove tags',
    download: 'Download',
    downloadLong: 'Download the originals',
    date: 'Date',
    dateLong: 'Change the date',
    place: 'Place',
    placeLong: 'Change the place',
    trash: 'Trash',
    trashLong: 'Move to the trash',
    restore: 'Restore',
    restoreLong: 'Take out of the trash',
    takeOut: 'Remove',
    takeOutLong: 'Remove from this album',
    move: 'Move within the album',
    before: 'Before which photo?',
    toEnd: 'To the end',
    cover: 'Use as the cover',
    addTo: (album: string) => `Add to ${album}`,
    more: 'More'
  },

  /** What came of it. The number is a text such as "12 photos". */
  done: {
    favourite: (photos: string, on: boolean) => (on ? `${photos} added to the favourites` : `${photos} removed from the favourites`),
    album: (photos: string, album: string) => `${photos} added to ${album}`,
    outOfAlbum: (photos: string) => `${photos} removed from the album`,
    tags: (photos: string) => `Tags of ${photos} changed`,
    stars: (photos: string) => `Stars of ${photos} changed`,
    caption: (photos: string) => `Caption of ${photos} changed`,
    date: (photos: string) => `Date of ${photos} changed`,
    place: (photos: string) => `Place of ${photos} changed`,
    trash: (photos: string) => `${photos} moved to the trash`,
    restore: (photos: string) => `${photos} restored`,
    cover: 'The album has a new cover.',
    nothing: 'Nothing had to be changed.',
    undone: 'Everything is as it was before.',
    undoProblem: 'Not everything could be undone. Look at the photos again.',
    problem: 'This did not work. Try again.',
    working: (done: number, all: number) => `${done.toLocaleString('en-GB')} of ${count(all)} done`,
    brokenOff: 'The connection broke. The gallery goes on with it, so look again in a moment.',
    stopped: 'This stopped before the end, so some photos may already be changed.',
    stillDownloading: 'One download is still running. Start this one when it has finished.',
    incomplete: (missing: number, all: number) =>
      `The folder of ${missing.toLocaleString('en-GB')} of these ${count(all)} is not available now. The download is without them, and says which ones are missing.`,
    outOfReach: 'The folder with these photos is not available now, so they cannot be downloaded.',
    otherNumber: 'Photos have been added or removed in the meantime. Look at the number again, and then try once more.',
    tooMany: (most: string) => `No more than ${most} can be chosen one by one. Choose all of them instead, or fewer.`,
    refused: {
      gone: (photos: string) => `${photos} could not be found any more.`,
      not_allowed: (photos: string) => `You may not change ${photos}.`,
      not_yours: (photos: string) => `Somebody else has added ${photos}. Only they or a manager of the library can do this.`,
      other_nextcloud: (photos: string) => `${photos} could not be moved. Only the person whose Nextcloud it is can do that.`,
      other_library: (photos: string) => `${photos} could not be added, because the album belongs to another library.`,
      new_tag: (photos: string) => `${photos} did not get the tag, because only managers of the library can make a new one.`,
      read_only: (photos: string) => `${photos} could not be moved, because the gallery may only read that folder.`,
      busy: (photos: string) => `The files are still being moved, so ${photos} could not be changed just now.`
    }
  },

  /** Photos on their way to the trash or back */
  moves: {
    title: 'What became of moved photos',
    pending: (photos: number) => (photos === 1 ? '1 photo is still being moved.' : `${photos.toLocaleString('en-GB')} photos are still being moved.`),
    problems: (photos: number) => `${count(photos)} could not be moved`,
    outcome: { trash: 'It is not in the trash.', restore: 'It is still in the trash.' },
    reasons: {
      refused: 'Nextcloud refused. The file may have changed, or you may not have the permission.',
      busy: 'Its file was in use in Nextcloud.',
      not_allowed: 'The gallery can no longer reach its folder.',
      unknown: 'The gallery could not find out what became of its file. The photo appears again as soon as the gallery finds it.',
      failed: 'Something went wrong on the way.'
    },
    all: (photos: number) => `Show all ${photos}`
  },

  albums: {
    none: 'There are no albums yet',
    noneHelp: 'Choose some photos and put them into an album, or start with an empty one.',
    create: 'New album',
    edit: 'Edit the album',
    addPhotos: 'Add photos',
    choose: (album: string) => `Photos for ${album}`,
    chooseHelp: 'Click the photos that belong in the album, and then add them.',
    back: 'All albums',
    backTo: (album: string) => `Back to ${album}`,
    empty: 'This album is empty',
    emptyHelp: 'Add photos here, or choose them on any page and put them into this album.',
    emptySmart: 'No photo fits this album',
    emptySmartHelp: 'It fills by itself as soon as there are photos that do.',
    gone: 'This album is not here',
    goneHelp: 'It may have been deleted, or it belongs to somebody else.',
    onlyYou: 'Only you',
    smart: 'Fills itself',
    onlyYouSee: 'Only you see it.',
    allSee: (library: string) => `Everyone in ${library} sees it.`,
    fillsWith: (conditions: string) => `It fills itself with: ${conditions}.`,
    fillsItself: 'It fills itself.',
    sort: 'Order of the albums',
    sorts: { photo: 'Newest photo first', created: 'Newest album first', name: 'By name' },
    unavailable: 'Its photos cannot be found right now',
    name: 'Name',
    description: 'Description',
    fills: 'This album fills itself with all photos that have these labels, also with later ones.',
    order: 'Order',
    byDate: 'By date, the oldest photo first',
    byHand: 'By hand',
    byHandHelp: 'Choose photos in the album, and move them in front of another one.',
    delete: 'Delete the album',
    deleteHelp: 'The album goes, and all its photos stay in the gallery.',
    reallyDelete: 'Delete it now',
    deleted: (album: string) => `${album} deleted. Its photos are still in the gallery.`
  },

  albumDialog: {
    title: (photos: string) => `Add ${photos} to an album`,
    name: 'Find an album, or name a new one',
    create: (name: string) => `Create “${name}”`,
    shared: (library: string) => `Everyone in ${library} can see it`,
    none: 'There are no albums yet. Write a name to make the first one.'
  },

  keys: {
    title: 'Keys',
    groups: [
      { name: 'Among the photos', keys: [
        ['← → ↑ ↓', 'From photo to photo, once Tab has reached one'], ['Enter', 'Open it'], ['X', 'Choose it'], ['Ctrl A', 'Choose all'],
        ['Delete', 'Move the chosen ones to the trash'], ['Esc', 'Choose none']
      ] },
      { name: 'In a photo', keys: [
        ['← →', 'The one before, and the next'], ['+ −', 'Closer, and further away'], ['F', 'Favourite'], ['I', 'Details'], ['Delete', 'Move it to the trash'], ['Esc', 'Back']
      ] },
      { name: 'Everywhere', keys: [['/', 'Search'], ['?', 'This list']] }
    ]
  },

  tagDialog: {
    title: (photos: string) => `Tags of ${photos}`,
    add: 'Add a tag',
    create: (name: string) => `New tag “${name}”`,
    unknown: 'There is no tag with this name. Managers of the library can make new ones.',
    present: 'Tags now',
    remove: (tag: string) => `Remove ${tag}`,
    keep: (tag: string) => `Keep ${tag}`
  },

  dateDialog: {
    title: (photos: string) => `Date of ${photos}`,
    day: 'Day',
    time: 'Time',
    timeHelp: 'Leave it empty if you only know the day.',
    how: 'What was wrong?',
    shift: 'The clock of the camera',
    shiftHelp: 'All photos move by the same time.',
    same: 'The day itself',
    sameHelp: 'All photos get the same date.',
    direction: 'They were taken',
    later: 'later',
    earlier: 'earlier',
    days: 'Days',
    hours: 'Hours',
    minutes: 'Minutes',
    example: (before: string, after: string) => `${before} becomes ${after}.`,
    fromFile: 'Use the date from the file again'
  },

  placeDialog: {
    title: (photos: string) => `Place of ${photos}`,
    search: 'Town or region',
    searchHelp: 'Or a position, such as 54.608, 18.801',
    position: (latitude: number, longitude: number) => `${latitude}, ${longitude}`,
    nothing: 'No place has this name.',
    fromFile: 'Use the place from the file again',
    none: 'Remove the place'
  }
};

export type Text = typeof en;
