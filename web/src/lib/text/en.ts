import { settingsTexts } from './en-settings';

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
    explain: (about: string) => `More about this: ${about}`,
    save: 'Save',
    copy: 'Copy',
    copied: 'Copied',
    undo: 'Undo',
    open: 'Open',
    tryAgain: 'Try again',
    saving: 'Saving…',
    loading: 'Loading…',
    loadProblem: 'This could not be loaded.',
    tryingAgain: 'This could not be loaded. The gallery tries again by itself.',
    saveProblem: 'This could not be saved. Try again.',
    saved: 'Saved.',
    signedOut: 'You have been signed out. Sign in again and repeat the change.'
  },

  ...settingsTexts,

  pages: {
    main: 'Main',
    photos: 'Photos',
    favourites: 'Favourites',
    albums: 'Albums',
    people: 'People',
    folders: 'Folders',
    places: 'Places',
    trash: 'Trash',
    settings: 'Settings',
    back: 'Back to the gallery',
    /** For the sidebar */
    narrower: 'Narrower',
    wider: 'Wider'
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
    noMeaning: 'The gallery cannot find photos by what they show right now. It tries again by itself.',
    unprepared: (photos: number) =>
      photos === 1
        ? 'One photo is not ready for this kind of search yet, so it may be missing here.'
        : `${count(photos)} are not ready for this kind of search yet, so some may be missing here.`
  },

  /** A model looks again at the photos that fit some words best. The times are such as "6 seconds". */
  look: {
    offer: (model: string) => `${model} can look at the best ones more closely and put them in a better order.`,
    at: (photos: number, all: boolean, time: string) => `${all ? 'All' : 'Best'} ${photos.toLocaleString('en-GB')}, ${time}`,
    with: 'with',
    begun: (model: string) => `${model} is looking at the photos.`,
    starting: (model: string, time: string) => `${model} is starting, which can take ${time}.`,
    looking: (model: string, done: number, all: number) => `${model} has looked at ${done.toLocaleString('en-GB')} of ${count(all)}.`,
    progress: 'Photos that it has looked at',
    stop: 'Stop',
    arranged: (model: string, photos: number) => (photos === 1 ? `${model} has looked at one photo.` : `${model} has looked at ${count(photos)} and put them in this order.`),
    leftOut: (photos: number) => (photos === 1 ? 'One photo kept its place, because the model may not have it or cannot read it.' : `${count(photos)} kept their places, because the model may not have them or cannot read them.`),
    found: (model: string) => `${model} has found another order for these photos.`,
    first: 'The photos are in the first order.',
    showFirst: 'Show the first order',
    showNew: 'Show the new order',
    silent: (model: string) => `${model} does not answer at the moment. The photos stay in the order they have.`,
    problem: 'That did not work. The photos stay in the order they have. Try again in a moment.'
  },

  /** What makes a new gallery better, offered above the photos one after the other */
  steps: {
    notNow: 'Not now',
    previews: {
      title: 'Choose how the previews look',
      /** How much space and time all of them take, such as "61 GB" and "2 days" */
      help: (space: string, time?: string) =>
        `The gallery makes smaller copies of all photos. As it is set now, they take about ${space}${time ? ` and ${time}` : ''}. That can still be changed without making many of them twice.`,
      go: 'Look at the choices'
    },
    search: {
      title: 'Find photos by what they show',
      help: 'Write “boat in the evening”, and the gallery finds it without any tags. For that, a model looks at every photo once, on your own server or at a service that you choose.',
      go: 'Set up this search'
    },
    faces: {
      title: 'Find people',
      help: 'The gallery can put the photos of one person together, and you say who it is. All of this happens on your own server.',
      go: 'Choose how'
    },
    family: {
      title: 'Let others in',
      help: 'Give your family and friends accounts of their own. You decide which photos they see.',
      go: 'Add an account'
    }
  },

  /** What is still on its way into the gallery */
  arrivals: {
    choose: 'Choose a folder on the server or in Nextcloud. The gallery shows the photos in it, and the files stay where they are.',
    waiting: (photos: number) => (photos === 1 ? 'One photo is on the way.' : `${count(photos)} are on the way, the newest first.`),
    looking: 'The gallery is still looking through the folders.',
    /** A rough time such as "3 hours" */
    time: (time: string) => `It takes about ${time} until all of them are here.`,
    progress: 'Photos that are here',
    more: 'All that is going on',
    folders: 'Folders with photos',
    first: 'The photos are on the way',
    firstHelp: 'The newest ones appear here in a moment. You can close this page: the gallery carries on without it.',
    outOfReach: 'The gallery cannot reach a folder at the moment. Its photos come as soon as it can.'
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
    sharper: 'Loading every detail…',
    notSharper: 'More detail is not available for this photo.',

    date: 'Date',
    place: 'Place',
    camera: 'Camera',
    file: 'File',
    albums: 'Albums',
    library: 'Library',
    tags: 'Tags',
    addedBy: 'Added by',
    noDate: 'No date',
    inTimeline: 'Show in the timeline',
    byHand: 'Set by hand',
    change: 'Change',
    changeDate: 'Change the date',
    changePlace: 'Change the place',
    changeName: 'Rename the file',
    changeTags: 'Change the tags',
    addTags: 'Add tags',
    noPlace: 'No place',
    caption: 'Caption',
    addCaption: 'Add a caption',
    changeCaption: 'Change the caption',
    rating: 'Rating',
    stars: (stars: number) => (stars === 1 ? '1 star' : `${stars} stars`),
    size: (width: number, height: number) => `${width} × ${height}`,
    description: 'Description by AI',
    noDownload: 'You cannot download this file, because it says exactly where the photo was taken.'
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
    tooMany: 'Too many wrong passwords have come from your connection. Wait a minute before you try again.',
    signInProblem: 'Signing in did not work. Try again in a moment.',
    withNextcloud: 'Sign in with Nextcloud',

    setUp: 'Set up your gallery',
    setUpHelp: 'Create your account first. It manages the photo folders, the settings and the accounts of other people.',
    closed: 'This gallery is waiting for a restart',
    closedHelp: 'The first account can only be created within an hour after a start, so that no stranger takes over a gallery that was forgotten. Run this on its server, in the folder with compose.yaml:',
    closedThen: 'This page then goes on by itself.',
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
    libraryTaken: 'There is a library already. Give yourself access to it in the settings under “Accounts”.',
    noLibrary: 'You have no library yet',
    noLibraryHelp: 'Ask the person who runs this gallery for access.'
  },

  /** The way through a new gallery */
  setup: {
    title: 'Setting up',
    steps: { photos: 'Your photos', previews: 'How they look', more: 'What else it does' },
    next: 'Go on',
    later: 'Finish later',

    photos: {
      title: 'Where are your photos?',
      help: 'They stay where they are, and the gallery shows them. You can add as many places as you like, now or later.',
      nextcloud: { name: 'In Nextcloud', help: 'At home or with a provider' },
      server: { name: 'In a folder on this server', help: 'Also on a drive or a network share that is connected to it' },
      device: { name: 'On the device in front of you', help: 'You upload them, and the gallery keeps them itself' },
      coming: 'These photos are coming in',
      elsewhere: 'Are there more somewhere else?',
      drop: 'Choose photos, or drop them anywhere on this page. They go on arriving while you look at the next steps.',
      choose: 'Choose photos',
      without: 'Go on without photos for now'
    },

    nextcloud: {
      address: 'Address of your Nextcloud',
      addressHelp: 'As in the browser. You can also paste the whole line from there.',
      use: 'Use this Nextcloud',
      look: 'Look for it on this server',
      looking: 'Looking…',
      found: 'There is a Nextcloud at this address. Is it yours?',
      onlyPlain: 'Your Nextcloud answers only without encryption. If that is all right in your network, press the button again.',
      notFound: 'There is none at the usual addresses of this server. Enter yours above.',
      itself: 'The gallery runs in a container, and “localhost” is that container. Enter the address under which other devices in your network open this Nextcloud.',
      onlyAtHome: 'An address with http:// only works in your own network. Use https:// for this one.',
      at: (host: string) => `The gallery now works with the Nextcloud at ${host}.`,
      account: 'Next, connect your account. Nextcloud opens in a window of its own and asks whether the gallery may have access.',
      another: 'Use another Nextcloud',
      behind: {
        about: 'how the gallery works with Nextcloud',
        access: 'You sign in to Nextcloud itself, so the gallery never sees your password. It gets one of its own, which you find in Nextcloud under “Security” and can withdraw there at any time.',
        files: 'It reads your photos in the same way as the Nextcloud apps do. It changes files only in folders for which you allow that later.',
        others: 'Other people connect their own accounts and choose their own folders.'
      }
    },

    server: {
      explain: 'The gallery runs in a container and sees only the folders that you give it. That takes a small file on the server.',
      folder: 'Folder on the server',
      folderHelp: 'With its whole path. For Windows, that is for example C:\\Users\\me\\Pictures.',
      file: 'Save this as compose.override.yaml, next to compose.yaml. If the file is there already, add only the last four lines to it, under “volumes:” in the part for “gallery”. If that line is missing there, add it as well.',
      run: 'Then run this in the same place:',
      waits: 'The gallery starts anew then, which takes a moment. Your folder appears here by itself.',
      another: 'Give the gallery another folder',
      instructions: 'More about this, also for drives that you plug in now and then'
    },

    previews: {
      title: 'How should your photos look?',
      help: 'For quick pages, the gallery makes smaller copies of your photos. Your original files stay as they are. This is the best time to choose, because most of the copies are still to be made.'
    },

    more: {
      title: 'What else should the gallery do?',
      help: 'All of this can wait, and you can change it in the settings at any time.',
      names: {
        search: 'Find photos by what they show',
        faces: 'Find people',
        map: 'Show where photos were taken on a map',
        pace: 'How much of this computer the gallery may take'
      },
      search: 'Look for “children on a beach”, without tags or names.',
      faces: 'The gallery puts the faces of one person together, and you say who it is. Nothing of this leaves your server.',
      map: 'Your browser gets the map from openfreemap.org, which learns which areas you look at. It gets no photos.',
      stronger: 'It begins with a model that is there at once. A stronger one, with terms of its own, is in the settings.',
      done: 'Show my photos',
      problem: (names: string) => `This could not be saved: ${names}. Try again, or do it later in the settings.`,
      anyway: 'Go to the photos'
    }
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
    progress: 'Progress',
    programs: 'Connected programs',
    folders: 'Folders with photos',
    library: 'Library',
    tags: 'Tags',
    descriptions: 'Descriptions',
    accounts: 'Accounts',
    ai: 'AI providers',
    nextcloud: 'Nextcloud',
    map: 'Map',
    importing: 'Importing',
    previews: 'Previews',
    faces: 'Faces',
    webhook: 'Webhook'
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
    owner: 'Also decides which services may look at the photos, and what the library is called.',
    manager: 'Adds photos, and corrects or deletes any photo of the library.',
    contributor: 'Adds photos, gives tags to all of them, and corrects or deletes those they have added themselves.',
    viewer: 'Looks at all photos, with favourites and stars of their own.',
    none: ''
  },
  precision: { exact: 'Exact places', coarse: 'Rough places', hidden: 'No places' },

  myAccount: {
    username: 'Username',
    administrator: 'Administrator of this gallery',
    language: 'Language',
    languageHelp: 'For this browser.',
    languageProblem: 'The browser does not store anything for this page, so the language stays as it is.',
    nextcloud: 'Nextcloud',
    nextcloudHelp: 'With a connected account you can sign in through Nextcloud and add folders from it.',
    connect: 'Connect Nextcloud',
    connected: (name: string) => `${name} is connected.`,
    reconnect: 'No new photos can arrive from this account until you connect it again.',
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
    signOut: 'Sign out',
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
      files: 'Upload, move and rename photos, move them to the trash and restore them',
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
    undoneSoon: 'The gallery goes through the photos first. In a few minutes, the folders are as they were before.',
    /** What happened to something that is not a photo. Only the name of a tag that a model has proposed can be ignored. */
    deed: (about: 'album' | 'tag' | 'file' | 'description' | 'person', what: 'created' | 'changed' | 'deleted' | 'ignored', name: string) =>
      ({ album: 'Album', tag: 'Tag', file: 'File', description: 'Descriptions', person: 'Person' })[about] + ` “${name}” ${what}`,
    /** What happened to faces that belong to nobody with a name */
    nameless: 'Faces without a name changed',
    /** What happened to a setting. The name is that of the folder, the library or the model, and for a member "Library: Person". */
    setting: {
      folder: (name: string, what: 'created' | 'changed' | 'deleted') => `Folder “${name}” ${what === 'created' ? 'added' : 'removed'}`,
      rules: (name: string) => `What is left out of the folder “${name}” changed`,
      importing: () => 'Settings for importing changed',
      previews: () => 'Settings for previews changed',
      faces: () => 'Setting for faces changed',
      map: () => 'Map changed',
      nextcloud: () => 'Address of Nextcloud changed',
      search_model: (name: string) => `Model “${name}” chosen for search by meaning`,
      library: (name: string, what: 'created' | 'changed' | 'deleted') => (what === 'created' ? `Library “${name}” created` : `Library renamed to “${name}”`),
      time_zone: (name: string) => `Time zone of the library “${name}” changed`,
      search: (name: string) => `Search by meaning in the library “${name}” switched on or off`,
      member: (name: string, what: 'created' | 'changed' | 'deleted') => `Access “${name}” ${{ created: 'given', changed: 'changed', deleted: 'taken away' }[what]}`
    }
  },

  /** What models write about photos */
  descriptions: {
    help: 'A model can write what your photos show, so that you find them by it. Choose photos anywhere in the gallery and then “Describe”, or begin with all of them.',
    all: 'Describe all photos',
    allPhotos: 'All photos',
    title: (photos: string) => `Describe ${photos}`,
    titleOpen: 'Describe photos',
    name: 'Name',
    what: 'What should be written?',
    details: { caption: 'A description', tags: 'Tags from your list', text: 'Text in the photo', landmarks: 'Landmarks' },
    who: 'Who writes it?',
    programs: 'A connected program',
    provider: (model: string, name: string) => `${model}, ${name}`,
    programsHelp: 'It takes the photos from the gallery when you tell it to.',
    notAllowed: 'This provider may not get photos of your library yet. Its owner can allow it in the settings of the library.',
    trial: (photos: number) => `Try it with ${photos} photos first`,
    trialHelp: 'They come from everywhere in your choice. The others follow when you have looked at the results.',
    live: 'Also describe photos that are added later',
    more: 'More settings',
    language: 'Language',
    instructions: 'What else should it know?',
    instructionsHelp: 'For example names of places that appear often.',
    condition: 'Only photos that …',
    conditionHelp: 'For example “show a building”. The model leaves out the others.',
    facts: 'What is it told besides the picture?',
    factNames: { date: 'The date', place: 'The name of the place', folder: 'The name of the folder', tags: 'Tags that people have given' },
    large: 'Send larger pictures',
    largeHelp: 'For small print and details. This takes longer and may cost more.',
    again: 'Also write anew what is there already',
    againHelp: 'What people have written or corrected stays.',
    finished: (photos: string) => `${photos} already have this and are left out.`,
    nothingLeft: 'All of these photos already have this.',
    begin: 'Start',
    begun: (name: string) => `“${name}” is in the queue.`,
    show: 'Show the queue',
    otherNumber: 'The number of photos has changed. Look at it again, and then start.',
    problem: 'This did not work. Try again.',
    none: 'No photos are waiting to be described.',
    progress: (done: number, all: number) => `${done.toLocaleString('en-GB')} of ${count(all)} described`,
    skipped: (photos: number) => `${photos.toLocaleString('en-GB')} left out`,
    failed: (photos: number) => `${photos.toLocaleString('en-GB')} did not work`,
    left: (minutes: number) => {
      const [number, unit] = minutes < 90 ? [minutes, 'minute'] : minutes < 2880 ? [minutes / 60, 'hour'] : [minutes / 1440, 'day'];
      const whole = Math.max(1, Math.round(number));
      return `about ${whole} ${unit}${whole === 1 ? '' : 's'} left`;
    },
    working: (model: string, program?: string) => (program ? `${model} is at work in “${program}”.` : `${model} is at work.`),
    waiting: 'Waiting for a connected program. Tell it, for example: “Describe photos from the queue of the gallery until it is empty.”',
    connect: 'Connect a program',
    paused: 'Paused',
    complete: 'Finished',
    last: (time: string, model: string) => `Last one on ${time} by ${model}`,
    tried: (photos: string) => `The trial is finished. Look at the results, and then let the other ${photos} follow.`,
    goOnWithAll: 'Go on with the others',
    pause: 'Pause',
    goOn: 'Go on',
    results: 'Results',
    first: 'Do this first',
    remove: 'Remove',
    problems: {
      no_answer: 'The provider does not answer. The gallery tries again by itself.',
      refused: 'The provider refuses the requests. Look at its settings.',
      not_allowed: 'This provider may not get the photos that are left. The owner of the library can change that in its settings.',
      limit: 'The limit of the provider is reached. The gallery goes on later by itself.'
    },
    removeTitle: (name: string) => `Remove “${name}” from the queue?`,
    removeHelp: 'Photos that are still waiting are not described then.',
    keep: 'Keep what is written',
    discard: 'Remove what is written too',
    discardHelp: 'Descriptions that were there before come back.',
    back: 'All descriptions',
    states: { done: 'Described', skipped: 'Left out', failed: 'Did not work' },
    reasons: {
      no_access: 'Whoever started this may no longer change the photo.',
      left_out: 'Its folder is left out of descriptions by AI.',
      no_picture: 'There is no picture of it, because its file could not be read.',
      no_answer: 'The model has not answered.',
      rejected: 'The provider did not accept this picture.',
      unusable_answer: 'The answers of the model were of no use.'
    } as Record<string, string>,
    noResults: { done: 'Nothing is described yet.', skipped: 'No photo was left out.', failed: 'Everything has worked so far.' },
    retry: 'Try these again',
    textIn: 'Text',
    earlier: 'Show more',
    proposed: 'Tags that are not on your list',
    proposedHelp: 'Models have proposed them. A new tag goes to all photos for which it was proposed.',
    add: 'Add',
    addOf: (tag: string) => `Add ${tag} to the tags`,
    use: 'Use another',
    useOf: (tag: string) => `Use another tag for ${tag}`,
    useWhich: (tag: string) => `Which tag instead of “${tag}”?`,
    ignore: 'Ignore',
    ignoreOf: (tag: string) => `Ignore ${tag}`
  },

  accounts: {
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
    moreAccess: 'Access to another library',
    chooseLibrary: 'Choose a library',
    you: 'this is you',
    isAdministrator: 'administrator',
    disabled: 'switched off',
    disable: 'Switch off this account',
    disableQuestion: (name: string) => `Switch off the account of ${name}?`,
    disableHelp: 'They are signed out at once and cannot sign in again. Their photos stay, but nothing new arrives from their folders.',
    disableProblem: 'The account could not be switched off. Try again.',
    enable: 'Switch on this account',
    enableHelp: 'Their photos are still here. Once it is switched on again, everything is as before: password, access and folders.',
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
    accessChanged: 'Somebody else has just changed this access. This is how it is now.',
    accessChangedUnseen: 'Somebody else has just changed this access. Load the page again to see how it is now.',
    usernameTaken: 'This username is taken.',
    addProblem: 'The account could not be created. Try again.',
    adding: 'Creating…',
    added: (name: string) => `${name} can sign in now.`,
    addedOnly: (name: string) => `${name} can sign in now, but not all of the access could be given. It is missing below.`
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
    meaning: 'What it means',
    meaningHelp: 'You can leave this empty. Models and programs read it when they choose tags for photos.',
    with: (names: string) => `with ${names}`,
    parts: 'Joined with this tag',
    separate: (name: string) => `Separate ${name} again`,
    separateShort: 'Separate again',
    separated: (name: string) => `${name} is a tag of its own again.`,
    separateProblem: 'The tag could not be separated. There may be one with this name already.',
    join: 'Join with another tag',
    into: 'Which one stays?',
    choose: 'Choose a tag',
    joinHelp: (name: string, stays: string) => `Photos with “${name}” then show “${stays}” instead. You can separate the two again.`,
    joinBelow: (name: string, stays: string) => `The tags below “${name}” move below “${stays}” and stay there.`,
    joinNow: 'Join',
    joined: (name: string, stays: string) => `${name} is now a part of ${stays}.`,
    joinProblem: 'The tags could not be joined. If both have a tag of the same name below them, join those two first.',
    add: 'Add',
    addBelow: (name: string) => `New tag below ${name}`,
    earlier: 'Earlier versions',
    goBack: 'Go back to this',
    changedElsewhere: 'Somebody else has just changed the tags. This is the present list.',
    problem: 'The tags could not be changed. There may be one with this name already.'
  },

  folders: {
    /** While somebody drags photos */
    carry: 'Let go above a folder. The files themselves move there, so other programs find them there too.',
    kinds: { nextcloud: 'in Nextcloud', server: 'on the server' },
    none: 'No folder is connected',
    noneHelp: 'The gallery can show the photos of folders that you already have, in Nextcloud or on the server. The files stay where they are.',
    path: 'Folders above',
    back: 'All folders',
    backTo: (folder: string) => `Back to ${folder}`,
    all: (photos: number) => `All in this folder and below it: ${count(photos)}`,
    gone: 'This folder is not here',
    goneHelp: 'It may have been moved or renamed, or there is no photo in it any more.',
    leaveOut: 'Leave this folder out',
    leaveOutQuestion: (folder: string) => `Leave out “${folder}”?`,
    leaveOutHelp: (photos: number) =>
      `${count(photos)} will leave the gallery, for everybody. The files stay as they are. You can let the folder in again in the settings, under “Folders with photos”.`,
    counting: 'Counting the photos…',
    leaveItOut: 'Leave it out',
    leftOut: (folder: string) => `“${folder}” is left out`,
    leavesSoon: (folder: string) => `The photos in “${folder}” leave the gallery in a moment`,
    returnsSoon: (folder: string) => `The photos in “${folder}” come back in a moment`,
    othersMeanwhile: 'Somebody else has just changed what is left out. Look at the number again before you go on.',
    othersSince: 'Somebody else has changed what is left out since then, so it stays as it is now.'
  },

  /** Managing the files themselves, where the gallery may do that */
  files: {
    newFolder: 'New folder',
    newFolderIn: (folder: string) => `New folder in “${folder}”`,
    create: 'Create',
    name: 'Name',
    noSlash: 'A name cannot have a slash in it.',
    badName: 'This name is not possible. Try another one.',
    rename: 'Rename',
    renameTitle: (name: string) => `Rename “${name}”`,
    move: 'Move',
    moveTitle: (folder: string) => `Move “${folder}”`,
    movePhotos: (photos: string) => `Move ${photos}`,
    moveTo: (folder: string) => `Move to “${folder}”`,
    onDisk: 'This changes the folder itself, so every other program sees it like this too.',
    belongs: 'RAW files, the videos of live photos and files with edits stay with their photo.',
    number: 'Add a number if a name is taken',
    numberHelp: 'Otherwise such a photo stays where it is.',
    created: (folder: string) => `Folder “${folder}” created`,
    renamed: (old: string, now: string) => `“${old}” is now called “${now}”`,
    movedFolder: (folder: string, to: string, name?: string) => `“${folder}” is now in “${to}”${name ? ` and called “${name}”` : ''}`,
    trashed: (folder: string) => `“${folder}” is in the trash`,
    trashTitle: (folder: string) => `Move “${folder}” to the trash?`,
    trashHelp: (photos: number, folders: number) =>
      photos || folders
        ? `With it go ${[photos && count(photos), folders && (folders === 1 ? '1 folder' : `${folders.toLocaleString('en-GB')} folders`)].filter(Boolean).join(' and ')}, for everybody. Photos can be restored from the trash.`
        : 'There are no photos in it.',
    trashOthers: (files: number) =>
      `${files === 1 ? '1 other file goes' : `${files.toLocaleString('en-GB')} other files go`} along. The gallery does not show them, so they only come back if you undo this. That stays possible under “What has been changed”.`,
    looking: 'Looking at what is in it…',
    otherContents: 'Something in the folder has changed in the meantime. Look at the numbers again.',
    empty: 'There is no photo here yet',
    emptyHelp: 'Upload some into this folder, or move photos here from another one.',
    history: 'What has been changed',
    nothing: 'No file or folder has been changed yet.',
    problems: {
      name_taken: 'There is already something with this name.',
      chosen_folder: 'This folder was chosen for the gallery, so its name and place stay.',
      used_elsewhere: 'Another library shows this folder, or one in it. It would lose the photos.',
      inside_itself: 'A folder cannot go into itself.',
      left_out: 'The rules of the folder would then show other photos than before. Change them first, in the settings under “Folders with photos”.',
      busy: 'Files in it are being moved at the moment. Try again when that is done.',
      too_many_photos: 'There are too many photos in it. Move the folders in it to the trash one by one.',
      other_drive: 'The gallery only moves files within one chosen folder.',
      in_trash: 'Something in the folder changed at the last moment, and it could not go back. So it is in the trash now. You can undo this under “What has been changed”.',
      changed_since: 'Something has changed since then, so this cannot be undone.',
      not_allowed: 'Only owners and managers of the library can do this, and in Nextcloud only the person whose account it is.',
      folder_refused: 'Nextcloud did not allow this. Either you may not change this folder there, or it does not take such a name.',
      folder_locked: 'Somebody else is working on a file in this folder in Nextcloud at the moment. Try again later.',
      folder_no_room: 'There is no space left in this Nextcloud account.',
      folder_unreachable: 'Nextcloud does not answer at the moment. Try again later.',
      folder_no_answer: 'Nextcloud did not say whether it has done this. The gallery looks again in about a quarter of an hour, so wait until then.',
      folder_password_refused: 'Nextcloud does not accept the password of the gallery any more. Connect your account once more in the settings, under “My account”.',
      folder_no_trash:
        'Nextcloud would delete this folder for good, so it stays where it is. This happens if somebody else shares it with you, if it is in external storage, or if the trash there is switched off.'
    } as Record<string, string>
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
    byHand: 'The rules under “Advanced” say more than ticks can show.',
    instead: 'Start again with ticks',
    names: {
      label: 'Leave out by name',
      help: 'Folders and files with this name stay out, wherever they are. * stands for anything, as in *_cover.jpg',
      add: 'Leave out',
      remove: (name: string) => `Let ${name} in again`,
      slash: 'Type only a name, without a slash.',
      addFirst: 'Press “Leave out” first, or empty this field.'
    },
    leaveTitle: 'Take photos out of the gallery?',
    leave: (photos: number) =>
      `${count(photos)} will leave the gallery, for everybody. The files stay as they are. If you let them in again, they come back with their tags and albums.`,
    examples: 'Some of these photos',
    takeOut: 'Take them out',
    working: 'The gallery is going through the photos. Until it is done, everything stays as it was.',
    stop: 'Stop',
    stopped: 'Nothing was changed.',
    failed: 'The last change did not go through, so everything is as it was. Save it again.',
    saved: 'The folders are saved.',
    tooManyFolders: 'These are too many single folders and rules. Tick a folder above them instead.',
    changedElsewhere: 'Somebody else has just changed the folders. This is how they are now.',
    changedUnseen: 'Somebody else has just changed the folders. How they are now could not be loaded.'
  },

  /** What comes in, rule by rule, for those who want to say it exactly. */
  rules: {
    title: 'Advanced',
    help: 'Every file goes through these rules from top to bottom, and the last one that fits decides. A path begins below the chosen folder, such as /2024/Hel/beach.jpg',
    folded: 'Capital and small letters count as the same in these rules.',
    others: 'Files that no rule fits',
    list: 'Rules',
    fresh: 'New rule',
    what: 'What happens',
    actions: { include: 'Come in', exclude: 'Stay out' },
    kind: 'Kind of rule',
    kinds: { prefix: 'A folder with everything in it', exact: 'One file', glob: 'Pattern', regex: 'Regular expression' },
    patterns: { prefix: 'Folder', exact: 'File', glob: 'Pattern', regex: 'Regular expression' },
    name: 'Name',
    hints: {
      prefix: 'For example /Work',
      exact: 'For example /Work/plan.jpg',
      glob: '* is anything within a name, and ** any number of folders. For example /**/Screenshots/*.png',
      regex: 'It has to fit the whole path. (?i) at the beginning takes capital and small letters alike. For example (?i).*/img_\\d+\\.png'
    },
    add: 'Add the rule',
    up: (rule: number) => `Move rule ${rule} up`,
    down: (rule: number) => `Move rule ${rule} down`,
    remove: (rule: number) => `Remove rule ${rule}`,
    tryPath: 'Try a path',
    tryIt: 'Try',
    answer: (included: boolean, rule?: number) =>
      `This file ${included ? 'comes in' : 'stays out'}${rule ? `, because of rule ${rule}.` : '. No rule fits it.'}`,
    notInGallery: 'This file stays out, because it is left out of the whole gallery.',
    invalid: (reason: string) => `The gallery does not understand one of the rules: ${reason}`
  },

  places: {
    show: (photos: number) => `Show ${count(photos)}`,
    group: (place: string | undefined, photos: number) => (place ? `${place}, ${count(photos)}` : count(photos)),
    none: 'These places could also be on a map.',
    noneHelp: 'There is a free one that needs no account.',
    noneHelpOthers: 'An administrator can choose one in the settings.',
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
      `${folder ?? 'The gallery’s own storage'}${library ? ` (${library})` : ''}`,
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

  /** Who is in the photos */
  people: {
    off: 'This gallery does not look for people in the photos.',
    none: 'Nobody has been found yet',
    noneHelp: 'The gallery goes through all photos in the background, the newest first. People appear here once it has found a face several times.',
    unsearched: (photos: number) =>
      photos === 1
        ? 'The gallery still has to look for faces in one photo.'
        : `The gallery still has to look for faces in ${count(photos)}, so somebody may be missing here.`,
    unnamed: 'Without a name',
    who: 'Who is this?',
    nameThem: 'Name them',
    nameThis: (photos: string) => `Somebody without a name, ${photos}. Who is this?`,
    name: 'Name',
    face: (number: number) => `Face ${number}`,
    takeOut: 'If one of them is somebody else, click it.',
    skip: 'Skip',
    hide: 'Hide',
    hideLong: 'Do not show on the page with all people',
    isHidden: 'Not on the page with all people',
    hiddenOnes: 'Hidden',
    showHidden: (people: number) => `Show hidden people (${people.toLocaleString('en-GB')})`,
    small: (groups: number) => (groups === 1 ? 'Show one more, with only one or two faces' : `Show ${groups.toLocaleString('en-GB')} more, with only one or two faces`),
    more: 'Show more',
    same: 'Is this the same person?',
    yes: 'Yes',
    no: 'No',
    later: 'Later',
    edit: 'Change the name',
    sameName: (name: string) => `There is already somebody called ${name}. If this is the same person, all photos come together.`,
    join: 'Same person',
    choosePeople: 'Choose',
    chooseSame: 'Who is the same person?',
    choose: (name: string, photos: string) => `Choose: ${name}, ${photos}`,
    chosen: (people: number) => `${people} chosen`,
    whichName: 'Which name is right?',
    nameLater: 'Name later',
    asked: (reason: string) => `An assistant asks this: “${reason}”`,
    findMore: (name: string) => `Find more of ${name}`,
    findMoreOf: 'Find more of this person',
    alsoThis: (name: string) => `Who of them is also ${name}?`,
    tickThem: 'Tick everybody who is the same person. The most alike come first, and those further down are often strangers.',
    nobodyAlike: 'Nobody else looks like this person.',
    back: 'All people',
    backTo: (name: string) => `Back to ${name}`,
    gone: 'There is nobody here any more',
    goneHelp: 'Somebody may have put these photos together with others, or you may not be allowed to see them.',
    noPhotos: 'No photos',
    noPhotosHelp: 'All of them are in the trash, or somebody has said that they show another person.',
    check: (faces: number) => (faces === 1 ? 'Check one face' : `Check ${faces.toLocaleString('en-GB')} faces`),
    isThis: (name: string) => `Is this ${name}?`,
    clickWrong: 'Click those that are somebody else. The least certain ones come first.',
    verdict: (right: number, wrong: number, name: string) =>
      (!wrong ? (right === 1 ? `This is ${name}` : `All ${right} are ${name}`)
        : !right ? `This is not ${name}`
        : `${wrong} ${wrong === 1 ? 'is' : 'are'} not ${name}, ${right} ${right === 1 ? 'is' : 'are'}`),
    left: (faces: number) => `${faces.toLocaleString('en-GB')} more after these`,
    allChecked: 'All faces are checked',
    toPhotos: (name: string) => `See the photos with ${name}`,
    not: (name: string) => `This is not ${name}`,
    useFace: 'Show this face for the person',
    mark: 'Mark somebody',
    markHelp: 'Tap or click the face. Then move and enlarge the photo until it fills the frame.',
    unmark: (name: string) => `Remove the mark for ${name}`,
    changeWho: (name: string) => `Change or remove ${name}`,
    noFace: 'Their face cannot be seen',
    add: 'Add a person',
    whoIsIn: (photos: number) => (photos === 1 ? 'Who is in this photo?' : `Who is in these ${count(photos)}?`),
    addHelp: 'For somebody whose face cannot be seen, for example from behind. The gallery does not learn from it what they look like.',
    tooManyPhotos: (most: string) => `Somebody can be added to no more than ${most} at once.`,
    severalLibraries: 'These photos are in several libraries, and each has its own people. Choose photos from one of them.',

    /** What came of it */
    named: (name: string) => `${name} has a name now.`,
    joined: (name: string) => `All photos are together now: ${name}`,
    apart: 'They stay apart.',
    hid: 'No longer shown here.',
    notIn: (photos: string, name: string) => `${photos} no longer with ${name}`,
    newCover: 'This face stands for the person now.',
    marked: (name: string) => `${name} is marked in this photo.`,
    unmarked: (name: string) => `The mark for ${name} is gone.`,
    given: (name: string) => `This is ${name} now.`,
    added: (name: string, photos: string) => `${name} added to ${photos}`,
    somebodyThere: 'The gallery has already found somebody with a name here. You can change that in the details.',
    checked: (faces: number, name: string) => `${faces === 1 ? 'One face' : `${faces} faces`} checked: ${name}`,
    changedSince: 'Something else has changed since then, so this cannot be undone.'
  },

  search: {
    title: 'Search',
    placeholder: 'Places, tags, dates, folders',
    found: 'Suggestions',
    words: (text: string) => `Everything with “${text}”`,
    showing: (text: string) => `Photos that show “${text}”`,
    allIn: (library: string) => `Everything in ${library}`,
    /** What a typed line finds. The conditions are names such as “John Smith, not Xiaomi”. */
    finds: (conditions: string) => `Photos: ${conditions}`,
    clear: 'Empty the field',
    suggested: (number: number) => (number === 1 ? 'One suggestion' : `${number} suggestions`),
    /** The words that somebody can type before a colon. The English ones work in every language. */
    typed: {
      person: 'person', tag: 'tag', place: 'place', album: 'album', folder: 'folder', camera: 'camera',
      after: 'after', before: 'before', date: 'date', format: 'format', stars: 'stars', has: 'has', file: 'file', is: 'is'
    },
    /** What can stand after `has:` and `is:` */
    values: { people: 'people', text: 'text', caption: 'caption', date: 'date', camera: 'camera', tag: 'tag', album: 'album', place: 'place', favourite: 'favourite' },
    problems: {
      empty: (word: string) => `Write what you are looking for after “${word}:”.`,
      several: (name: string) => `Several things are called “${name}”. Choose one from the list.`,
      unclear: (name: string) => `Nothing is called just “${name}”. Choose something from the list, or write the whole name in quotation marks.`,
      mixed: 'With AND and OR beside each other, nobody can tell what belongs together. Leave AND out, and OR joins the two names beside it.',
      or: 'OR only works right between two tags, people, places, albums, dates, cameras, folders or formats, and not behind a minus. Leave it out, and a photo has to have both.',
      failed: 'The gallery could not look up these names. Try again.',
      none: {
        person: (name: string) => `There is no person called “${name}”.`,
        tag: (name: string) => `There is no tag called “${name}”.`,
        place: (name: string) => `There are no photos from a place called “${name}”.`,
        album: (name: string) => `There is no album called “${name}”.`,
        folder: (name: string) => `There is no folder called “${name}”.`,
        camera: (name: string) => `There are no photos from a camera called “${name}”.`,
        after: (time: string) => `“${time}” is no date. Write it as 2024, 2024-07 or 2024-07-19.`,
        before: (time: string) => `“${time}” is no date. Write it as 2024, 2024-07 or 2024-07-19.`,
        date: (time: string) => `There are no photos from “${time}”. You can write 2024, 2024-07, 2024-07-19 or July 2024.`,
        format: (name: string) => `The gallery does not know the format “${name}”. It knows JPEG, HEIC, PNG, WebP, AVIF, JPEG XL, TIFF and RAW.`,
        stars: (number: string) => `“${number}” is no number of stars. Write a number from 1 to 5.`,
        has: (thing: string) => `The gallery cannot look for photos that have “${thing}”. Choose something from the list.`,
        is: (thing: string) => `The gallery does not know “is:${thing}”. You can write “is:favourite”.`
      }
    },
    /** What a photo has, whatever it is */
    present: { people: 'A face found', text: 'Text read in it', caption: 'With a caption', date: 'With a date', camera: 'With a known camera', tag: 'With a tag', album: 'In an album' },
    /** In which something is missing. Nobody may have looked yet, so these promise nothing. */
    absent: { people: 'No face found', text: 'No text read in it', caption: 'Without a caption', date: 'Without a date', camera: 'Without a known camera', tag: 'Without a tag', album: 'In no album', favourite: 'Not a favourite' },
    inFileName: (text: string) => `“${text}” in the file name`,
    addedBy: (person: string) => `Added by ${person}`,
    /** The kind is a name such as JPEG. */
    files: (kind: string) => `${kind} files`,
    takenSince: (day: string) => `Taken since ${day}`,
    takenUntil: (day: string) => `Taken up to ${day}`,
    addedOn: (day: string) => `Added on ${day}`,
    addedSince: (day: string) => `Added since ${day}`,
    addedUntil: (day: string) => `Added up to ${day}`,
    /** The period is one day or several, such as "1 – 19 July 2024". */
    addedDuring: (period: string) => `Added ${period}`,
    season: (season: 'spring' | 'summer' | 'autumn' | 'winter', year: string) => `${{ spring: 'Spring', summer: 'Summer', autumn: 'Autumn', winter: 'Winter' }[season]} ${year}`,
    similar: 'Similar photos',
    nameless: 'Faces without a name',
    quoted: (text: string) => `“${text}”`,
    remove: (label: string) => `Remove ${label}`,
    area: 'Part of the map',
    or: 'or',
    and: 'and',
    /** What somebody writes before a condition to leave it out. NOT works in every language. */
    without: 'not',
    /** In the middle of a sentence */
    not: (label: string) => `not ${label}`,
    /** As a label of its own */
    leftOut: (label: string) => `Not ${label}`,
    leaveOut: 'Leave these photos out',
    bringBack: 'Show only these photos',
    gone: 'No longer there',
    all: 'Choose all',
    keep: 'Keep as an album',
    order: 'Order',
    orders: { best: 'Best match first', newest: 'Newest first', oldest: 'Oldest first' },
    /** `model` is the one that has looked at them again. */
    dated: (model?: string) => (model ? `By date you see only the photos that ${model} finds fitting.` : 'By date you see only the photos that fit best.'),
    noneFits: 'None of these photos fits well enough',
    noneFitsHelp: (model: string) => `${model} has looked at the best ones. With “Best match first” you see them all the same.`,
    none: 'No photo has all of this',
    noneHelp: 'Take one of the labels away to see more.',
    noneNamed: (text: string) => `The gallery has looked for “${text}” in names, descriptions and tags. It can also look at what the photos show.`,
    named: {
      favourite: 'Favourites',
      raw: 'RAW files',
      'one-star': 'One star or more',
      'two-stars': 'Two stars or more',
      'three-stars': 'Three stars or more',
      'four-stars': 'Four stars or more',
      'five-stars': 'Five stars',
      located: 'With a place',
      'no-place': 'Without a place',
      recent: 'Added in the last 30 days'
    }
  },

  /** The window with everything that a search can be about */
  panel: {
    open: 'Search with more choices',
    text: 'Look for',
    where: 'Where to look',
    meaning: 'What the photos show',
    words: 'Names, tags, places and descriptions',
    thoroughly: 'How thoroughly',
    atOnce: 'A quick look',
    again: (photos: number, time: string) => `Look again at the best ${photos.toLocaleString('en-GB')}, ${time}`,
    model: 'Model for that',
    only: 'Only these photos',
    filter: 'Person, place, tag, album, folder or camera',
    nothing: 'No photos fit that together with the rest.',
    from: 'Taken from',
    until: 'Until',
    stars: 'Stars',
    orMore: (stars: number) => (stars === 5 ? '5' : `${stars} or more`),
    type: 'Kind of file',
    any: 'Any',
    always: 'Always search like this',
    alwaysHelp: 'Enter in the search field then looks in the same place, as thoroughly, on this device.',
    clear: 'Clear'
  },

  /** The window that explains the search */
  searchHelp: {
    title: 'How search works',
    words: 'Each word has to be in the name of the file, a tag, a place, a folder, an album, the camera, a date such as “July 2024”, the caption or the description.',
    meaning: 'Write what you remember, such as “two boats in the evening”. A model has looked at the photos and finds those that come closest, also without any tags.',
    again: 'A second model can look at the best ones again and put them in a better order. That takes longer.',
    /** Where a model works. Outside, it gets the photos and the words. */
    runs: {
      here: (model: string) => `${model} does this on the computer of the gallery.`,
      network: (model: string) => `${model} does this on a computer in the network of the gallery.`,
      outside: (model: string, service?: string) => `${model} does this outside, ${service ? `at ${service}` : 'at a service on the internet'}, and gets your words and small copies of the photos.`
    },
    none: 'Your libraries do not have this yet. Whoever runs the gallery can set it up.',
    unknown: 'The gallery cannot say at the moment which models it uses.',
    typing: 'What you can type',
    /** What can stand after the word, and what it finds */
    examples: {
      person: ['John', 'Somebody with a name'],
      tag: ['Sea', 'With the tags below it'],
      place: ['Sopot', 'A town or a country'],
      album: ['Summer', 'An album'],
      folder: ['Camera', 'With all that is in it'],
      camera: ['Canon', 'A maker or a model'],
      after: ['2020', '2020 and later'],
      before: ['2023', 'Until the end of 2022'],
      date: ['July 2024', 'Or 2024-07-19'],
      format: ['HEIC', 'Or JPEG, PNG, RAW…'],
      stars: ['4', 'Four stars or more'],
      has: ['caption', 'Or people, text…'],
      file: ['Screenshot', 'In the name of the file'],
      is: ['favourite', 'Your favourites']
    } satisfies Record<string, [value: string, finds: string]>,
    without: ['Meme', 'All but these'],
    together: 'NOT means the same as the minus. Two people, tags or albums mean both, and with OR between them, one is enough. Of two places, dates, cameras, folders or formats, one is always enough. A name of several words belongs in quotation marks.',
    missing: 'When a photo is missing',
    /** Only for the search by what photos show */
    unseen: [
      'The model has not looked at it yet, or may not have the photos of this library.',
      'By date, you see only the photos that fit well. “Best match first” shows the best 500.'
    ],
    reasons: [
      'Words do not look for people. Write “person:” and the name.',
      'A photo without a date is in no month and no year.'
    ]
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
    folder: 'Folder',
    folderLong: 'Move to another folder',
    describe: 'Describe',
    describeLong: 'Let a model describe them',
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
    severalTags: 'Tags changed',
    stars: (photos: string) => `Stars of ${photos} changed`,
    caption: (photos: string) => `Caption of ${photos} changed`,
    text: (photos: string) => `Text in ${photos} changed`,
    landmarks: (photos: string) => `Landmarks of ${photos} changed`,
    date: (photos: string) => `Date of ${photos} changed`,
    place: (photos: string) => `Place of ${photos} changed`,
    /** `along` counts the files that belong to the photos, such as their edits. */
    move: (photos: string, folder: string, along: number) =>
      `${photos} moved to “${folder}”${along ? `, together with ${along === 1 ? '1 other file' : `${along.toLocaleString('en-GB')} other files`}` : ''}`,
    rename: (name: string) => `The file is now called “${name}”`,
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
    partly: 'Only a part of this has worked. Undo it, or try the rest again.',
    stillDownloading: 'One download is still running. Start this one when it has finished.',
    incomplete: (missing: number, all: number) =>
      `The folder of ${missing.toLocaleString('en-GB')} of these ${count(all)} is not available now. The download is without them, and says which ones are missing.`,
    outOfReach: 'The folder with these photos is not available now, so they cannot be downloaded.',
    withoutPlaces: (missing: number, all: number) =>
      `The download is without ${missing.toLocaleString('en-GB')} of these ${count(all)}. Their files say exactly where they were taken, and you may not see that here.`,
    allPlaces: 'You cannot download these files, because they say exactly where the photos were taken.',
    noneToDownload: (outOfReach: number, withPlaces: number) =>
      `You cannot download these files. Some are in a folder that is not available now (${outOfReach.toLocaleString('en-GB')}), and the others say exactly where the photos were taken (${withPlaces.toLocaleString('en-GB')}).`,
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
      not_in_trash: (photos: string) => `${photos} could not be restored, because the files are not in the trash of their folder any more.`,
      busy: (photos: string) => `The files are still being moved, so ${photos} could not be changed just now.`,
      changed_since: (photos: string) => `Somebody has changed ${photos} again since then, and that stays.`,
      taken: (photos: string) => `${photos} stayed as before, because there is already a file with the same name.`,
      other_drive: (photos: string) => `${photos} stayed in place, because the gallery only moves files within one chosen folder.`,
      left_out: (photos: string) => `${photos} stayed as before. The rules of the folder would leave the files out with their new name or place.`,
      changed: (photos: string) => `${photos} stayed as before, because somebody has just changed or moved the files.`,
      away: (photos: string) => `The folder is not there at the moment, so ${photos} stayed as before. Perhaps its drive is not connected.`,
      disk_full: (photos: string) => `The disk is full, so ${photos} stayed in place.`,
      not_permitted: (photos: string) => `${photos} stayed as before, because the gallery runs as a user who may not change these files.`,
      drive_unsuitable: (photos: string) => `${photos} stayed as before, because the drive cannot move a file without the risk of replacing another one.`,
      refused: (photos: string) => `Nextcloud did not allow this, so ${photos} stayed as before.`,
      locked: (photos: string) => `${photos} stayed as before, because somebody else is working on the files in Nextcloud at the moment.`,
      no_room: (photos: string) => `There is no space left in this Nextcloud account, so ${photos} stayed as before.`,
      unreachable: (photos: string) => `Nextcloud does not answer at the moment, so ${photos} stayed as before.`,
      no_answer: (photos: string) => `Nextcloud did not say what became of ${photos}. The gallery looks again in about a quarter of an hour.`,
      password_refused: (photos: string) =>
        `${photos} stayed as before, because Nextcloud does not accept the password of the gallery any more. Connect your account once more in the settings, under “My account”.`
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
      no_trash: 'Nextcloud keeps no deleted files at the moment, so the photo would have been lost.',
      not_allowed: 'The gallery can no longer reach its folder.',
      unknown: 'The gallery could not find out what became of its file. The photo appears again as soon as the gallery finds it.',
      changed: 'Its file has just been changed or moved by somebody else.',
      away: 'Its folder was not there. Perhaps a drive is not connected.',
      read_only: 'The gallery can only read its folder.',
      not_permitted: 'The gallery runs as a user who may not change this file.',
      disk_full: 'The disk with its folder is full.',
      drive_unsuitable: 'Its drive cannot move a file without the risk of replacing another one.',
      locked: 'Somebody else is working on its file in Nextcloud.',
      no_room: 'There is no space left in the Nextcloud account.',
      unreachable: 'Nextcloud did not answer.',
      password_refused: 'Nextcloud does not accept the password of the gallery any more. Connect the account once more in the settings, under “My account”.',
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
    needed: 'An album that everyone sees takes its photos from this one, so this one cannot be only for you.',
    none: 'There are no albums yet. Write a name to make the first one.'
  },

  keys: {
    title: 'Keys',
    groups: [
      { name: 'Among the photos', keys: [
        ['← → ↑ ↓', 'From photo to photo, once Tab has reached one'], ['Enter', 'Open it'], ['X', 'Choose it'], ['Shift X', 'Choose its whole day'], ['Ctrl A', 'Choose all'],
        ['Delete', 'Move the chosen ones to the trash, but not in an album'], ['Esc', 'Choose none']
      ] },
      { name: 'In a photo', keys: [
        ['← →', 'The one before, and the next'], ['+ −', 'Closer, and further away'], ['← → ↑ ↓', 'Around in an enlarged photo'],
        ['PgUp PgDn', 'The one before, and the next, also while it is enlarged'], ['F', 'Favourite'], ['I', 'Details'], ['Delete', 'Move it to the trash'], ['Esc', 'Back']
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
