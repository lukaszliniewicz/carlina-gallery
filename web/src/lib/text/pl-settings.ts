import type { settingsTexts } from './en-settings';
import { many, number, photos } from './pl-count';

const accounts = many('konto', 'konta', 'kont');

/** The words of the settings in Polish. */
export const polishSettingsTexts: typeof settingsTexts = {
  sources: {
    help: 'Galeria pokazuje zdjęcia z tych folderów i sama szuka w nich nowych.',
    add: 'Dodaj folder',
    none: 'Nie ma jeszcze żadnych folderów.',
    loadProblem: 'Nie udało się wczytać folderów. Załaduj stronę ponownie.',
    connectFirst: 'Aby dodać folder, połącz najpierw swoje konto Nextcloud.',
    toAccount: 'Przejdź do strony „Moje konto”',
    serverHelp: 'Foldery z tego serwera trzeba najpierw wpisać do pliku compose.yaml.',
    askAdministrator: 'Foldery może dodać administrator.',
    where: 'Gdzie są zdjęcia?',
    inNextcloud: (account) => `Nextcloud, ${account}`,
    onServer: (root) => (root ? `Ten serwer, ${root}` : 'Ten serwer'),
    whose: 'Do której biblioteki należą?',
    addThis: (folder) => `Dodaj „${folder}”`,
    addAll: 'Dodaj wszystko',
    problems: {
      source_conflict: 'Ten folder albo folder nad nim lub pod nim jest już w galerii.',
      source_forbidden: 'Nie możesz dodać tego folderu do tej biblioteki.',
      source_not_found: 'Nie znaleziono folderu.',
      invalid_source_input: 'Galeria nie może użyć tego folderu. Wybierz go z listy.'
    },
    addProblem: 'Nie udało się dodać folderu. Spróbuj ponownie.',

    folder: 'Folder',
    allFiles: 'Wszystkie pliki',
    placeFor: (place, library) => `${place}, biblioteka ${library}`,
    look: 'Sprawdź teraz',
    lookProblem: 'Galeria nie może teraz przejrzeć tego folderu.',
    looking: 'Szukanie nowych zdjęć',
    lookingLeft: (folders) => `Szukanie nowych zdjęć, do sprawdzenia: ${many('folder', 'foldery', 'folderów')(folders)}`,
    looked: ({ day, time }) => `Ostatnio sprawdzono ${day ?? 'dzisiaj'} o ${time}`,
    looksSoon: 'Galeria zaraz przejrzy ten folder',
    unavailableSince: ({ day, time }) => `Niedostępny od ${day ?? 'dzisiaj'}, od ${time}`,
    photosStay: 'Zdjęcia, które już są w galerii, pozostają widoczne.',
    triesNow: 'Galeria próbuje teraz ponownie.',
    photos,
    waiting: (count) => `${number(count)} w drodze`,
    failed: (count) => `Nie udało się odczytać: ${number(count)}`,
    failedProblem: 'Nie udało się wczytać listy. Spróbuj ponownie.',
    failedNone: 'Nie ma już żadnych.',
    failedLast: (count) => `To ostatnie z nich: ${number(count)}.`,
    retry: 'Spróbuj ze wszystkimi ponownie',
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    leftOut: 'Co jest pominięte',
    examples: (names, all) => (all ? names : `Na przykład ${names}`),
    chooseLater: 'Foldery będzie można wybrać, gdy ten znów będzie dostępny.',
    remove: 'Usuń',
    removeQuestion: (folder, library) => `Usunąć folder „${folder}” z biblioteki „${library}”?`,
    removeHelp: 'Jego zdjęcia znikną z galerii, u wszystkich. Pliki pozostaną bez zmian.',
    removeProblem: 'Nie udało się usunąć folderu.',

    unavailable: {
      not_reachable: 'Brak odpowiedzi.',
      not_found: 'Ten folder już nie istnieje.',
      not_permitted: 'Galeria nie ma prawa czytać tego folderu.',
      folder_empty: 'Folder jest pusty. Może dysk nie jest podłączony.',
      other_folder: 'W tym miejscu jest coś innego. Może podłączono inny dysk.',
      password_refused: 'Nextcloud nie przyjmuje już hasła. Połącz konto ponownie.',
      nextcloud_off: 'Administrator wyłączył Nextcloud.',
      not_offered: 'Ten folder nie jest już dostępny dla galerii na tym serwerze.'
    },
    unavailableOther: 'Nie można go odczytać.',
    failures: {
      not_found: 'Nie znaleziono pliku.',
      not_permitted: 'Galeria nie ma prawa czytać tego pliku.',
      changed: 'Plik wciąż się zmieniał.',
      unreadable: 'Nie udało się odczytać pliku.',
      broken: 'Plik jest uszkodzony albo nietypowy.'
    },
    failureOther: 'Nie udało się odczytać pliku.',
    skipped: {
      empty: many('pusty plik', 'puste pliki', 'pustych plików'),
      link: many('odnośnik do innego miejsca', 'odnośniki do innych miejsc', 'odnośników do innych miejsc'),
      name: many('nazwa zbyt długa lub nieczytelna', 'nazwy zbyt długie lub nieczytelne', 'nazw zbyt długich lub nieczytelnych'),
      not_found: many('folder, który Nextcloud wymienia, ale go nie znajduje', 'foldery, które Nextcloud wymienia, ale ich nie znajduje', 'folderów, które Nextcloud wymienia, ale ich nie znajduje'),
      not_permitted: many('plik lub folder, którego galeria nie może czytać', 'pliki lub foldery, których galeria nie może czytać', 'plików lub folderów, których galeria nie może czytać'),
      other_drive: many('folder na innym dysku. Dodaj go osobno.', 'foldery na innych dyskach. Dodaj je osobno.', 'folderów na innych dyskach. Dodaj je osobno.'),
      special_file: many('plik systemowy', 'pliki systemowe', 'plików systemowych'),
      storage_away: many('niepodłączony magazyn zewnętrzny', 'niepodłączone magazyny zewnętrzne', 'niepodłączonych magazynów zewnętrznych'),
      too_large: many('zdjęcie powyżej limitu rozmiaru', 'zdjęcia powyżej limitu rozmiaru', 'zdjęć powyżej limitu rozmiaru'),
      unreadable: many('nieczytelny plik lub folder', 'nieczytelne pliki lub foldery', 'nieczytelnych plików lub folderów'),
      unsupported: many(
        'plik, który nie jest zdjęciem albo ma nieznany galerii format',
        'pliki, które nie są zdjęciami albo mają nieznany galerii format, na przykład filmy',
        'plików, które nie są zdjęciami albo mają nieznany galerii format, na przykład filmy'
      )
    },
    skippedOther: many('inny plik', 'inne pliki', 'innych plików')
  },

  picker: {
    folder: 'Folder',
    above: 'Foldery nadrzędne',
    all: 'Wszystkie foldery',
    more: 'Pokaż więcej folderów',
    tooMany: 'Jest w nim zbyt wiele folderów, aby je wymienić. Możesz dodać cały folder.',
    none: 'Nie ma w nim innych folderów.',
    problems: {
      403: 'Nie masz dostępu do tego folderu.',
      404: 'Tego folderu już nie ma.',
      503: 'Foldery są w tej chwili nieosiągalne.'
    },
    problem: 'Nie udało się wczytać folderów.'
  },

  timeZone: {
    title: (library) => `Strefa czasowa biblioteki ${library}`,
    help: 'Zdjęcia pokazują czas z zegara aparatu. Strefy czasowej potrzebują tylko te, których data pochodzi z samego pliku.',
    label: 'Strefa czasowa',
    saved: 'Zmieniono strefę czasową.',
    loadProblem: 'Nie udało się wczytać strefy czasowej. Spróbuj za chwilę.',
    problem: 'Nie udało się zmienić strefy czasowej. Spróbuj za chwilę.'
  },

  mapSettings: {
    question: 'Jaką mapę pokazywać na stronie „Miejsca”?',
    free: 'OpenFreeMap',
    freeHelp: 'Szczegółowa mapa całego świata, za darmo i bez konta. Przeglądarka pobiera widoczny fragment mapy z openfreemap.org, więc ten serwis dowiaduje się, jakie okolice są oglądane. Nie dostaje żadnych zdjęć.',
    own: 'Inna mapa',
    ownHelp: 'Z własnego serwera map albo od dostawcy, u którego masz konto.',
    address: 'Adres stylu mapy',
    addressHelp: 'Styl dla MapLibre. Kafelki, czcionki i ikony mapy muszą pochodzić z tego samego serwera co styl.',
    none: 'Bez mapy',
    noneHelp: 'Nic nie jest pobierane z innych serwerów.',
    openMap: 'Otwórz mapę',
    invalid: 'Nie można użyć tego adresu. Wpisz go w całości, zaczynając od https://',
    loadProblem: 'Nie udało się wczytać ustawień mapy. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać mapy. Spróbuj ponownie.'
  },

  nextcloudServer: {
    question: 'Gdzie jest Twój Nextcloud?',
    address: 'Adres',
    addressHelp: 'Każda osoba łączy własne konto i wybiera z niego foldery. Zostaw puste, jeśli nie używasz Nextcloud.',
    ownNetwork: 'Serwer jest w mojej własnej sieci',
    ownNetworkHelp: 'Na przykład urządzenie w domu albo dostępne przez VPN, taki jak Tailscale.',
    test: 'Sprawdź połączenie',
    testing: 'Sprawdzanie…',
    tested: (version) => `Połączono z Nextcloud ${version}.`,
    testProblem: 'Nie udało się sprawdzić połączenia. Spróbuj ponownie.',
    saved: 'Zapisano. Każdy może teraz połączyć swoje konto na stronie „Moje konto”.',
    savedOff: 'Zapisano. Galeria nie korzysta już z Nextcloud.',
    loadProblem: 'Nie udało się wczytać ustawień Nextcloud. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać serwera. Spróbuj ponownie.',
    moves: (count) => `Pod obecnym adresem połączono: ${accounts(count)}. Zmień go tylko wtedy, gdy przeniesiono ten sam Nextcloud. Wszyscy połączą się wtedy ponownie, a zdjęcia, tagi i albumy pozostaną.`,
    turnsOff: 'Galeria przestanie wtedy szukać nowych zdjęć w Nextcloud. Konta, tagi i albumy pozostaną, a po ponownym zapisaniu tego samego adresu galeria ruszy od miejsca, w którym skończyła.',
    turnsOnAgain: (count) => `Wcześniej połączono: ${accounts(count)}. Z tym samym adresem będą działać od razu. Inny wpisz tylko wtedy, gdy przeniesiono ten sam Nextcloud. Wszyscy połączą się wtedy ponownie.`,
    problems: {
      invalid_nextcloud_address: 'Nie można użyć tego adresu. Wpisz go tak jak w przeglądarce, na przykład https://cloud.example.com',
      nextcloud_unreachable: 'Pod tym adresem nic nie odpowiada. Sprawdź pisownię oraz to, czy serwer działa.',
      nextcloud_certificate: 'Serwer nie ma ważnego certyfikatu dla tego adresu. Galeria potrzebuje takiego, który przyjmują przeglądarki.',
      nextcloud_private_address: 'Ten adres prowadzi do własnej sieci. Zaznacz pole powyżej i sprawdź jeszcze raz.',
      nextcloud_public_address: 'Ten adres prowadzi do internetu. Usuń zaznaczenie pola powyżej i sprawdź jeszcze raz.',
      not_nextcloud: 'Pod tym adresem odpowiada serwer, ale nie jest to Nextcloud.',
      nextcloud_maintenance: 'Nextcloud jest w trybie konserwacji. Spróbuj, gdy ta się skończy.',
      nextcloud_address_in_use: 'Pod tym adresem są już konta z innego Nextcloud, więc nie można tu przenieść obecnych.'
    }
  },

  previewSettings: {
    question: 'Jak galeria ma przygotowywać zdjęcia?',
    help: 'Galeria pokazuje mniejsze kopie, dzięki czemu strony otwierają się szybko. Tworzy je sama i nie zmienia oryginałów.',
    inAdvance: 'Twórz duże podglądy z wyprzedzeniem',
    inAdvanceHelp: 'Każde zdjęcie otworzy się wtedy od razu, kosztem miejsca na dysku. W przeciwnym razie duży podgląd powstaje, gdy ktoś pierwszy raz otworzy zdjęcie.',
    waiting: (count) => `Na podgląd czeka jeszcze: ${photos(count)}.`,
    ready: 'Wszystkie podglądy są gotowe.',
    failed: (count) => `Nie udało się odczytać: ${photos(count)}.`,
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    again: 'Utwórz wszystkie podglądy od nowa',
    againHelp: 'Przydatne tylko wtedy, gdy podglądy wyglądają źle albo gdy poprawia je aktualizacja. Obecne pozostaną, dopóki nowe nie będą gotowe.',
    againProblem: 'Nie udało się zlecić podglądów. Spróbuj ponownie.',
    loadProblem: 'Nie udało się wczytać ustawień podglądów. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  },

  importSettings: {
    question: 'Jak mają trafiać tu nowe zdjęcia?',
    look: 'Szukaj nowych zdjęć',
    lookHelp: 'W folderach z Nextcloud i z tego serwera. Zdjęcia przesłane w przeglądarce pojawiają się od razu.',
    everyMinutes: (minutes) => `co ${many('minutę', 'minuty', 'minut')(minutes)}`,
    everyHours: (hours) => (hours === 1 ? 'co godzinę' : hours === 24 ? 'raz dziennie' : `co ${many('godzinę', 'godziny', 'godzin')(hours)}`),
    largest: 'Największy plik',
    largestHelp: 'Większe pliki galeria pomija. Po zwiększeniu limitu znajdzie je przy następnym sprawdzeniu.',
    space: 'Miejsce na pliki w drodze',
    spaceHelp: 'Zdjęcia z Nextcloud są na chwilę kopiowane na ten serwer, aby powstały podglądy. Więcej miejsca pomaga, gdy naraz przychodzi wiele dużych plików.',
    invalid: 'Te limity do siebie nie pasują.',
    loadProblem: 'Nie udało się wczytać ustawień importu. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać limitów. Spróbuj ponownie.'
  },

  searchSettings: {
    title: (library) => `Szukanie według treści w bibliotece ${library}`,
    noModel: 'Nie ma jeszcze modelu do szukania.',
    connect: 'Podłącz model',
    find: 'Znajduj zdjęcia po tym, co przedstawiają',
    findHelp: 'Możesz wtedy szukać na przykład „dzieci na plaży”, bez tagów i nazw.',
    modelLooks: (model) => `W tym celu ${model} ogląda każde zdjęcie, także nowe.`,
    paused: 'Nowe zdjęcia czekają, bo osoba, która to włączyła, nie zarządza już tą biblioteką.',
    switchOn: 'Włącz ponownie',
    switchOnProblem: 'Nie udało się włączyć szukania. Spróbuj ponownie.',
    noAnswer: (model) => `${model} w tej chwili nie odpowiada.`,
    ready: (count) => `Można znaleźć: ${photos(count)}.`,
    waiting: (count) => `Czeka: ${photos(count)}.`,
    failed: (count) => `Nie udało się: ${photos(count)}.`,
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    which: (model) => `Które zdjęcia może dostawać ${model}?`,
    whichNext: (model) => `Nowym modelem galerii będzie ${model}. Które zdjęcia może dostawać?`,
    whichHelp: 'To usługa spoza galerii. Dostaje mniejszą kopię każdego zdjęcia i tekst każdego wyszukiwania.',
    uploaded: 'Przesłane zdjęcia',
    otherFolder: 'Folder innej osoby',
    serverFolder: 'Folder na serwerze',
    accountFolder: (account, folder) => `${account}, ${folder ? `folder ${folder}` : 'wszystkie pliki'}`,
    ownerDecides: 'Może o tym zdecydować tylko osoba, do której należy folder.',
    managerDecides: 'Może o tym zdecydować tylko właściciel lub zarządzający biblioteką.',
    outdated: 'Od czasu Twojej zgody coś się zmieniło. Potwierdź ją ponownie.',
    forbidden: 'Nie możesz o tym zdecydować. Być może zmieniła się Twoja rola albo folder. Załaduj stronę ponownie.',
    modelChanged: 'Galeria używa już innego modelu. Załaduj stronę ponownie.',
    loadProblem: 'Nie udało się wczytać ustawień szukania. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  }
};
