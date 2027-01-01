import type { settingsTexts } from './en-settings';
import { faces, files, many, number, photos } from './pl-count';

/** A small number that is measured, such as 3,4 */
const few = (measured: number) => measured.toLocaleString('pl', { maximumSignificantDigits: 2 });
const accounts = many('konto', 'konta', 'kont');

/** The words of the settings in Polish. */
export const polishSettingsTexts: typeof settingsTexts = {
  progress: {
    help: 'Galeria robi to wszystko sama, także wtedy, gdy nikt jej nie otwiera.',
    none: 'Nic się teraz nie dzieje. Gdy pojawią się zdjęcia, zobaczysz tu, co galeria z nimi robi.',
    photosFrom: (folder) => `Zdjęcia z folderu „${folder}”`,
    descriptions: (name) => `Opisy: ${name}`,
    allHere: 'Wszystkie zdjęcia już tu są.',
    of: (done, all) => `${done} z ${all}`,
    left: (time) => `Jeszcze mniej więcej ${time}`,
    look: 'Ta praca teraz stoi. Powód jest w jej ustawieniach.',
    program: 'Czeka na połączony program.'
  },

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
    addTicked: 'Dodaj zaznaczone',
    everything: 'Trafi tu wszystko, co w nim jest, także nowe foldery.',
    leaveOut: 'Pomiń niektóre foldery',
    another: 'Wybierz inny folder',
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
    notices: (seconds) =>
      seconds === 0
        ? 'Zmiany pojawiają się w ciągu kilku sekund'
        : `Galeria szuka zmian co ${seconds < 120 ? many('sekundę', 'sekundy', 'sekund')(seconds) : many('minutę', 'minuty', 'minut')(Math.round(seconds / 60))}`,
    unavailableSince: ({ day, time }) => `Niedostępny od ${day ?? 'dzisiaj'}, od ${time}`,
    photosStay: 'Zdjęcia, które już są w galerii, pozostają widoczne.',
    paused: 'Nowe zdjęcia nie przychodzą',
    pausedHelp: 'Konto osoby, która dodała ten folder, jest wyłączone.',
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
    removeHelp: 'Jego zdjęcia znikną z galerii, u wszystkich. Pliki pozostaną bez zmian. Jeśli dodasz folder ponownie, zdjęcia wrócą ze swoimi albumami i tagami.',
    removeProblem: 'Nie udało się usunąć folderu.',

    unavailable: {
      not_reachable: 'Brak odpowiedzi.',
      not_found: 'Ten folder już nie istnieje.',
      not_permitted: 'Galeria nie ma prawa czytać tego folderu.',
      folder_empty: 'Folder jest pusty. Może dysk nie jest podłączony.',
      other_folder: 'W tym miejscu jest coś innego. Może podłączono inny dysk. Jeśli to właściwy dysk, usuń tu folder i dodaj go ponownie.',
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
      broken: 'Plik jest uszkodzony albo nietypowy.',
      unsupported: 'Jest w nim kilka obrazów, na przykład animacja. Galeria jeszcze tego nie pokazuje.',
      too_many_pixels: 'Ma więcej pikseli, niż galeria potrafi odczytać.',
      interrupted: 'Podczas odczytywania tego pliku praca galerii została kilka razy przerwana.'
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

  mayChange: {
    title: 'Co galeria może tu robić',
    look: 'Tylko oglądać',
    lookHelp: 'Galeria pokazuje zdjęcia i niczego w folderze nie zmienia.',
    change: 'Także zmieniać pliki',
    changeHelp: 'Możesz przesyłać zdjęcia do tego folderu, porządkować je w innych folderach, zmieniać ich nazwy i przenosić je do kosza.',
    question: (folder) => `Pozwolić galerii zmieniać pliki w folderze „${folder}”?`,
    means: (library, others) => [
      `Każdy, kto może zmieniać zdjęcia w bibliotece ${library}, może przesyłać je do tego folderu, także z telefonu.`,
      `Kto zarządza biblioteką ${library}, może zmieniać nazwy zdjęć i folderów, przenosić je i usuwać, także te, które umieścił tu ktoś inny.`,
      'Zdjęcia w koszu trafiają do ukrytego folderu „.carlina-trash” w tym folderze. Można je przywrócić, a miejsce zajmują, dopóki właściciel biblioteki nie usunie ich na dobre.',
      ...(others ? [`Ten folder widać też tutaj: ${others}. Co trafi do kosza, zniknie i tam.`] : [])
    ],
    nextcloud: 'Czy ten folder należy do Nextcloud?',
    nextcloudHelp:
      'Wtedy Nextcloud zauważa zmiany dopiero po przeskanowaniu folderu albo gdy potem wskażesz tutaj, który to folder w Nextcloud. Przeniesione zdjęcie jest dla niego nowym plikiem, bez udostępnień i ulubionych, a tego, co usuniesz tutaj, nie ma w koszu Nextcloud. Jeśli zamiast tego połączysz swoje konto Nextcloud i tam dodasz ten folder, nic takiego się nie dzieje.',
    inNextcloud:
      'Robi to, o co ją poprosisz, o ile Nextcloud Ci na to pozwala: tworzy foldery oraz zmienia nazwy zdjęć i folderów, przenosi je lub usuwa. Nikt inny nie może stąd zmieniać tych plików. Udostępnienia i ulubione pozostają, a to, co usuniesz, trafia do kosza w Nextcloud.',
    allow: 'Pozwól zmieniać pliki',
    trying: 'Galeria sprawdza, czy potrafi…',
    on: 'Galeria może teraz zmieniać pliki w tym folderze.',
    off: 'Galeria teraz tylko ogląda. To, co jest w koszu tego folderu, tam zostaje.',
    problem: 'Nie udało się tego zmienić. Spróbuj ponownie.',
    problems: {
      folder_away: 'Tego folderu teraz nie ma. Może jego dysk nie jest podłączony.',
      folder_read_only: 'Galeria może ten folder tylko czytać. Usuń „:ro” za nim w pliku compose.override.yaml, uruchom „docker compose up --detach” i spróbuj ponownie.',
      folder_not_permitted: 'Galeria działa jako użytkownik, który nie może zmieniać plików w tym folderze. Instrukcja instalacji mówi, jak wybrać innego.',
      folder_disk_full: 'Dysk z tym folderem jest pełny.',
      folder_drive_unsuitable: 'Na tym dysku galeria nie może przenieść pliku bez ryzyka, że zastąpi inny. Dlatego tylko ogląda.',
      folder_changed: 'Coś w folderze właśnie się zmieniło. Spróbuj ponownie.'
    }
  },

  fromDisk: {
    title: 'Czy ten folder jest też na tym serwerze?',
    help: 'Wtedy galeria może czytać zdjęcia z dysku, zamiast pobierać każde z Nextcloud. Tak jest dużo szybciej. Zdjęcia zachowują albumy, tagi, ulubione i osoby.',
    choose: 'Czytaj z dysku',
    on: 'Galeria czyta ten folder z dysku',
    onHelp: (root, path) =>
      `Znajduje pliki w „${path === '/' ? root : root + path}” na tym serwerze, a zmienia je przez Nextcloud. Jeśli jakiegoś pliku tam brakuje lub jest inny, nadal pobiera go z Nextcloud.`,
    change: 'Zmień',
    stop: 'Pobieraj znów z Nextcloud',
    question: (folder) => `Gdzie na tym serwerze jest „${folder}”?`,
    where: 'Miejsce',
    whereHelp: 'Otwórz folder, w którym Nextcloud trzyma te pliki. Galeria porówna do tysiąca z nich i na razie niczego nie zmieni.',
    compare: (folder) => `Porównaj z „${folder}”`,
    comparing: 'Porównywanie…',
    sure: (folder) => `Czytać „${folder}” z dysku?`,
    same: (looked) => `Porównano ${files(looked)}. Wszystko się zgadza.`,
    mostly: (looked, others) => `Porównano ${files(looked)}. Na dysku brakuje lub różni się: ${number(others)}.`,
    ways: 'Jak galeria ma zmieniać te pliki?',
    through: 'Przez Nextcloud (zalecane)',
    throughHelp: 'Nextcloud wie o każdej zmianie, więc udostępnienia, ulubione i jego kosz działają dalej. Pliki, których na dysku brakuje lub które są inne, nadal przychodzą z Nextcloud. W każdej chwili możesz to cofnąć.',
    without: 'Na dysku',
    withoutHelp: 'Galeria nie potrzebuje już Nextcloud do tego folderu. Nowe zdjęcia pojawiają się w ciągu kilku sekund, także przy wyłączonym Nextcloud. Ale zdjęcie, które tu przeniesiesz, jest dla Nextcloud nowym plikiem, bez udostępnień i ulubionych.',
    means: [
      'Galeria pokazuje to, co jest na dysku. Przejrzy raz cały folder. Do tego czasu widać wszystkie zdjęcia, ale niektórych nie da się otworzyć w pełnym rozmiarze.',
      'Na początku będzie tylko oglądać. Jeśli chcesz znów zmieniać stąd nazwy zdjęć, przenosić je lub usuwać, możesz na to potem pozwolić, a galeria powie Nextcloud o każdej zmianie.',
      'Nie wyśle już zdjęć z tego folderu do usług AI, dopóki właściciel biblioteki na to nie pozwoli.',
      'Nie można tego odwrócić. Można tylko usunąć ten folder i dodać go ponownie z Nextcloud, ale jego zdjęcia byłyby wtedy nowe.'
    ],
    take: 'Czytaj z dysku',
    changing: 'Przełączanie…',
    done: 'Galeria czyta teraz ten folder z dysku.',
    problem: 'Nie udało się tego dokończyć. Odśwież stronę, żeby zobaczyć, co się zmieniło, i dopiero wtedy spróbuj ponownie.',
    problems: {
      not_the_same: 'To inny folder albo Nextcloud szyfruje swoje pliki. Zbyt wielu brakuje lub są inne.',
      nothing_to_compare: 'Galeria nie zna jeszcze żadnego zdjęcia z tego folderu, więc nie ma czego porównać. Spróbuj ponownie, gdy pojawią się pierwsze.',
      still_busy: 'Galeria jeszcze coś w tym folderze przenosi, usuwa lub przesyła. Spróbuj ponownie za kilka minut.',
      trash_not_empty: 'Niektóre zdjęcia z tego folderu są w koszu. Przywróć je albo opróżnij kosz w Nextcloud i spróbuj ponownie, gdy galeria przejrzy folder.',
      unusable_names: 'Niektóre nazwy w tym folderze zawierają znak, którego galeria nie może użyć na dysku, na przykład „\\”. Najpierw zmień nazwy tych plików lub folderów w Nextcloud.',
      source_conflict: 'Ta biblioteka ma już ten folder z dysku albo inny, który jest w nim lub go zawiera.'
    }
  },

  tellNextcloud: {
    title: 'Czy ten folder widać też w Nextcloud?',
    help: 'Wskaż go tam. Po każdej zmianie galeria prosi Nextcloud, żeby do niego zajrzał, więc zmiana wkrótce pojawia się także tam i w jego aplikacjach. Przeniesione zdjęcie nadal jest dla Nextcloud nowym plikiem, bez udostępnień i ulubionych.',
    connectFirst: 'Aby go wskazać, najpierw połącz swoje konto Nextcloud.',
    choose: 'Wskaż w Nextcloud',
    another: 'Wybierz inny folder',
    stop: 'Nie informuj już Nextcloud',
    question: (folder) => `Który folder w Nextcloud to „${folder}”?`,
    compares: 'Galeria najpierw porówna kilka zdjęć, żeby łatwiej było uniknąć pomyłki.',
    account: 'Konto',
    take: (folder) => `Wybierz „${folder}”`,
    comparing: 'Porównywanie…',
    waits: 'Nextcloud dowie się o następnej zmianie.',
    worked: ({ day, time }) => `Nextcloud ostatnio dowiedział się o zmianie ${day ?? 'dzisiaj'} o ${time}.`,
    problem: 'Nie udało się tego zapisać. Spróbuj ponownie.',
    other: 'Nie udało się poinformować Nextcloud o ostatniej zmianie.',
    problems: {
      not_the_same: 'To inny folder. Są w nim inne zdjęcia.',
      nothing_to_compare: 'Galeria nie zna jeszcze żadnego zdjęcia z tego folderu, więc nie ma czego porównać. Spróbuj ponownie, gdy pojawią się pierwsze.',
      may_not_change: 'Galeria tylko ogląda ten folder, więc nie ma o czym informować.',
      unreachable: 'Nextcloud teraz nie odpowiada.',
      password_refused: 'Nextcloud nie przyjmuje już tego połączenia. Połącz konto ponownie na stronie Moje konto.',
      off: 'Nextcloud jest wyłączony w ustawieniach.',
      folder_missing: 'W Nextcloud nie ma już tego folderu.',
      not_permitted: 'To konto nie może otworzyć tego folderu w Nextcloud.',
      old_names_stay:
        'Nextcloud widzi to, co nowe, ale nadal pokazuje pliki, których już nie ma. Jeśli folder jest tam magazynem zewnętrznym, ustaw w jego opcjach sprawdzanie zmian przy każdym bezpośrednim dostępie. W folderze danych samego Nextcloud pomaga tylko skanowanie.'
    }
  },

  webhook: {
    help: 'Gdy galeria zmieni pliki w folderach na tym serwerze, może wysłać ich nazwy pod wybrany adres. Inne programy, na przykład kopia zapasowa albo serwer multimediów, od razu o tym wiedzą. Instrukcja instalacji pokazuje, jak wygląda taka wiadomość.',
    address: 'Adres',
    addressHelp: 'Zaczyna się od https:// albo od http://, jeśli jest na tym komputerze lub w Twojej własnej sieci.',
    secret: 'Sekret',
    secretHelp: 'Galeria podpisuje nim każdą wiadomość, żeby drugi program mógł poznać, że jest prawdziwa. Wpisz tam ten sam. Zobaczysz go tylko, dopóki nie opuścisz tej strony.',
    keeps: 'Zostaw puste, aby zachować obecny.',
    make: 'Wymyśl sekret',
    trying: 'Sprawdzanie…',
    stop: 'Przestań wysyłać',
    works: 'Działa. Adres odpowiedział.',
    stopped: 'Galeria niczego już nie wysyła.',
    worked: ({ day, time }) => `Adres ostatnio odpowiedział ${day ?? 'dzisiaj'} o ${time}.`,
    again: 'Adres jest zapisany, a galeria spróbuje ponownie przy następnej zmianie.',
    loadProblem: 'Nie udało się wczytać tego ustawienia. Odśwież stronę, aby spróbować ponownie.',
    problem: 'Nie udało się zapisać tego ustawienia. Spróbuj ponownie.',
    other: 'Ostatnia wiadomość nie dotarła.',
    refused: {
      invalid_address: 'Tego adresu nie można użyć. Wpisz go w całości, zaczynając od https://',
      invalid_secret: 'Sekret musi mieć od 16 do 256 znaków. Przy nowym adresie trzeba go też wpisać ponownie.'
    },
    problems: {
      unreachable: 'Pod tym adresem nic nie odpowiada.',
      certificate: 'Adres nie ma ważnego certyfikatu.',
      not_encrypted: 'Ten adres jest poza Twoją siecią, więc potrzebuje https://. Inaczej inni po drodze mogliby odczytać nazwy Twoich plików.',
      redirected: 'Adres odsyła galerię pod inny. Wpisz tamten.',
      refused: 'Adres odpowiada błędem. Może jest tam wpisany inny sekret.'
    }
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

  libraries: {
    title: 'Biblioteki',
    help: 'Zdjęcia w bibliotece widzą te osoby, które mają do niej dostęp. Kto chce mieć zdjęcia tylko dla siebie, potrzebuje własnej.',
    add: 'Dodaj bibliotekę',
    name: 'Nazwa biblioteki',
    owner: 'Należy do',
    own: 'Z własną biblioteką',
    ownHelp: 'Nikt inny nie widzi w niej zdjęć, dopóki administrator nie nada mu dostępu.',
    added: (library) => `Biblioteka ${library} jest gotowa.`,
    taken: 'Inna biblioteka ma już tę nazwę.',
    addProblem: 'Nie udało się dodać biblioteki. Spróbuj ponownie.',
    renamed: 'Zmieniono nazwę.',
    renameProblem: 'Nie udało się zmienić nazwy. Spróbuj ponownie.'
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
    notEncrypted: 'Przy http:// inni w Twojej sieci mogliby odczytać to, co galeria i Nextcloud sobie przesyłają, także hasła. Użyj https://, jeśli serwer je obsługuje.',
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
      nextcloud_not_encrypted: 'Adres z http:// działa tylko we własnej sieci. Zaznacz pole powyżej albo użyj https://.',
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
    quality: 'Jak dobrze mają wyglądać',
    qualities: {
      compact: { name: 'Mniejsze pliki', help: 'Wyglądają dobrze. W pełnym rozmiarze drobna wełna albo trawa bywa trochę mniej ostra niż w oryginale.' },
      balanced: { name: 'Złoty środek', help: 'Większość osób nie zauważy różnicy, nawet w pełnym rozmiarze.' },
      fine: { name: 'Najlepsza jakość', help: 'Dla dużych ekranów i uważnego oka. Pliki są większe.' }
    },
    own: {
      open: 'Zaawansowane',
      name: 'Własna liczba',
      help: 'Trafia do programu, który zapisuje duże podglądy. Im jest wyższa, tym bliżej im do oryginału i tym większe są pliki. Małe obrazy na osi czasu nigdy nie wyglądają gorzej niż przy wyborze „Złoty środek”.',
      number: 'Liczba określająca jakość',
      named: (value) => `Jakość ${value}`,
      score: (points) => `To wynik około ${points}.`,
      each: (size) => `Duży podgląd zajmuje około ${size}.`,
      unmeasured: 'Tak daleko nikt nie mierzył wyniku. Porównaj na zdjęciu, jak to wygląda.',
      behind: ([compact, balanced, fine], format) => `W plikach ${format} „Mniejsze pliki” to ${compact}, „Złoty środek” to ${balanced}, a „Najlepsza jakość” to ${fine}.`
    },
    format: 'Jaki rodzaj plików',
    formats: {
      jpeg: { name: 'JPEG', help: 'Pokaże go każda przeglądarka i każdy program.' },
      jxl: { name: 'JPEG XL', help: 'Mniejsze pliki tej samej jakości. Edge i przeglądarka w telefonach Samsung jeszcze ich nie pokazują, więc galeria przerabia dla nich każdy obraz, co trwa chwilę dłużej.' }
    },
    inAdvance: 'Twórz duże podglądy z wyprzedzeniem',
    inAdvanceHelp: 'Każde zdjęcie otworzy się wtedy od razu, kosztem miejsca na dysku. W przeciwnym razie duży podgląd powstaje, gdy ktoś pierwszy raz otworzy zdjęcie.',
    meaning: {
      title: (count) => (count === 1 ? 'Dla Twojego zdjęcia' : `Dla Twoich zdjęć (${number(count)})`),
      space: 'Miejsce na dysku',
      about: (amount) => `około ${amount}`,
      difference: (amount, less) => `, o ${amount} ${less ? 'mniej' : 'więcej'} niż teraz`,
      time: 'Przygotowanie wszystkich',
      duration: (time) => (time ? `mniej więcej ${time}` : 'niecałe dwie minuty'),
      opens: 'Otwarcie zdjęcia',
      opening: (time, first) => (first ? `${time}, za pierwszym razem ${first}` : time),
      tooLarge: (free) => `Tam, gdzie są podglądy, jest wolne tylko ${free}.`,
      measured: 'Na podstawie podglądów, które galeria już utworzyła. Czas otwarcia dotyczy łącza 20 Mbit/s.',
      estimated: 'Szacunek, dopóki galeria nie utworzy trochę podglądów. Czas otwarcia dotyczy łącza 20 Mbit/s.'
    },
    compare: {
      open: 'Porównaj je na zdjęciu',
      title: 'Jedno zdjęcie w dwóch jakościach',
      arrangement: 'Układ',
      line: 'Z linią',
      beside: 'Obok siebie',
      size: 'Rozmiar',
      whole: 'Całe zdjęcie',
      part: 'Zdjęcie w obu jakościach',
      divider: 'Linia między obrazami',
      left: 'Obraz po lewej',
      right: 'Obraz po prawej',
      original: 'Oryginał',
      name: (quality, format) => `${quality}, ${format}`,
      option: (quality, size) => `${quality}, ${size}`,
      use: 'Wybierz ten',
      another: 'Weź inne zdjęcie',
      making: 'Tworzenie obrazów…',
      noPhotos: 'Nie ma tu jeszcze żadnego zdjęcia.',
      busy: 'Ktoś inny właśnie porównuje. Spróbuj za chwilę.',
      problem: 'Nie udało się utworzyć obrazów. Spróbuj ponownie.'
    },
    behind: {
      quality: 'co oznaczają te trzy jakości',
      score: 'SSIMULACRA 2 to miara tego, jak blisko oryginału jest obraz. Opiera się na ocenach wielu osób i kończy na 100. Przy 70 prawie nikt nie zauważa wad, jeśli nie ma obok oryginału. Przy 80 większość osób nie widzi różnicy nawet wtedy, a przy 90 nawet wtedy, gdy oba obrazy pokazują się na zmianę.',
      average: 'Duże podglądy 37 zdjęć miały średnio takie wyniki. Pozostałe liczby to ustawienia programów, które zapisują pliki. Zdjęcia z szumem wypadają o kilka punktów gorzej. Małe obrazy na osi czasu mają zawsze co najmniej 75.',
      name: 'Wybór',
      points: 'Wynik',
      format: 'dlaczego są tylko dwa rodzaje plików',
      encoder: 'Pliki JPEG zapisuje jpegli. Są mniejsze niż te ze zwykłych programów.',
      others: 'Przy tym samym wyniku zmierzono cztery rodzaje plików. JPEG XL zajął o 20 procent mniej miejsca niż JPEG, a trwał o 14 procent dłużej. AVIF zajął o 14 procent mniej, ale trwał ponad cztery razy dłużej. Pliki WebP były większe niż JPEG. Dlatego tych dwóch tu nie ma.'
    },
    inAdvanceSpace: (space, count) => (count === 1 ? `W przypadku Twojego zdjęcia to około ${space} więcej.` : `W przypadku Twoich zdjęć (${number(count)}) to około ${space} więcej.`),
    saved: 'Zapisano. Nowe podglądy powstają już w ten sposób.',
    others: (count) => `Podglądy utworzone przy innym wyborze ma jeszcze: ${photos(count)}. Pozostaną bez zmian, dopóki nie zlecisz ich utworzenia od nowa.`,
    againOthers: 'Utwórz je od nowa',
    waiting: (count) => `Na podgląd czeka jeszcze: ${photos(count)}.`,
    ready: 'Wszystkie podglądy są gotowe.',
    failed: (count) => `Nie udało się odczytać: ${photos(count)}.`,
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    again: 'Utwórz wszystkie podglądy od nowa',
    againHelp: 'Przydatne tylko wtedy, gdy podglądy wyglądają źle albo gdy poprawia je aktualizacja. Obecne pozostaną, dopóki nowe nie będą gotowe.',
    againSpace: (needed, free) => `Dotychczasowe pliki zostaną na dysku jeszcze przez tydzień, więc przez ten czas potrzeba około ${needed} więcej. Wolne jest tylko ${free}.`,
    againProblem: 'Nie udało się zlecić podglądów. Spróbuj ponownie.',
    loadProblem: 'Nie udało się wczytać ustawień podglądów. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  },

  faceSettings: {
    question: 'Czy galeria ma szukać twarzy?',
    help: 'Galeria zbiera razem twarze tej samej osoby, a na stronie „Osoby” podajesz, kto to jest. Wszystko odbywa się na Twoim serwerze i żadne zdjęcie ani twarz go nie opuszcza. Każdy, kto widzi zdjęcie, zobaczy wtedy także imiona osób, które na nim są.',
    choices: {
      off: { title: 'Nie', help: 'Twarze znalezione wcześniej pozostaną, dopóki ich nie usuniesz.' },
      sface: { title: 'Tak, z wbudowanym modelem', help: 'Działa od razu i do każdego użytku. Gdy zdjęcia tej samej osoby dzielą lata, często bierze ją za kilka różnych.' },
      buffalo_l: { title: 'Tak, z mocniejszym modelem', help: 'W próbie na rodzinnych zdjęciach rozpoznał dwa razy więcej twarzy, a cztery razy więcej, gdy zdjęcia dzieliło co najmniej dziesięć lat. Trzeba go pobrać i ma własne warunki.' }
    },
    termsTitle: 'Mocniejszy model ma własne warunki.',
    terms: 'Nazywa się buffalo_l. Jego twórcy z InsightFace pozwalają go używać „for non-commercial research purposes only”, czyli wyłącznie do niekomercyjnych celów badawczych, dlatego nie ma go w samej galerii. Czy pasuje to do tego, co tu robisz, oceniasz Ty.',
    readTerms: 'Przeczytaj warunki',
    size: (megabytes) => `Galeria pobierze go z GitHuba jeden raz, ${number(megabytes)} MB. W każdej chwili możesz wrócić do wbudowanego modelu.`,
    accept: 'Akceptuję, pobierz',
    meanwhile: 'Dopóki nie będzie gotowy, pracuje wbudowany.',
    learning: {
      buffalo_l: (count) => `Mocniejszy model ma jeszcze do obejrzenia twarze na zdjęciach: ${number(count)}. Do tego czasu pracuje wbudowany. Nadane imiona pozostaną.`,
      sface: (count) => `Wbudowany model ma jeszcze do obejrzenia twarze na zdjęciach: ${number(count)}. Do tego czasu pracuje mocniejszy. Nadane imiona pozostaną.`
    },
    almost: 'Nowy model obejrzał już wszystkie twarze i za kilka minut przejmie pracę.',
    notAll: 'Nowy model nie zdołał obejrzeć wszystkich twarzy. Jeśli brakuje tylko kilku, za kilka minut przejmie pracę. W przeciwnym razie do ponownej próby pracuje poprzedni.',
    waiting: (count) => `Do przeszukania pozostało jeszcze: ${photos(count)}. W tym czasie można normalnie korzystać z galerii.`,
    ready: 'Wszystkie zdjęcia zostały przeszukane.',
    faces: (count) => `Znaleziono: ${faces(count)}.`,
    kept: (count) => `W galerii są nadal wcześniej znalezione twarze: ${number(count)}.`,
    failed: (count) => `Nie udało się przeszukać: ${photos(count)}.`,
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    remove: 'Usuń wszystko, co dotyczy twarzy',
    removeQuestion: 'Usunąć wszystko, co dotyczy twarzy?',
    removeHelp: 'Znikną twarze, imiona osób i wszystko, co o nich podano, a galeria przestanie szukać twarzy. Zdjęcia pozostaną bez zmian. Tego nie da się cofnąć.',
    removeMarked: (count) => `W tym zaznaczone ręcznie: ${faces(count)}. Galeria sama tego nie odtworzy.`,
    removeAnswer: 'Usuń',
    removeProblem: 'Nie udało się usunąć twarzy. Spróbuj ponownie.',
    loadProblem: 'Nie udało się wczytać ustawienia twarzy. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  },

  importSettings: {
    question: 'Jak mają trafiać tu nowe zdjęcia?',
    pace: 'Ile z komputera może na to brać',
    paces: {
      full: { name: 'Tyle, ile jest', help: (count) => `Pierwszy import skończy się najszybciej. Na tym komputerze naraz: ${photos(count)}.` },
      background: { name: 'Tylko część', help: (count) => `Dla komputera, który ma też inne zadania. Naraz: ${photos(count)}. Zdjęcia, które ktoś otwiera, i tak mają pierwszeństwo.` }
    },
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
    connect: 'Wybierz model',
    find: 'Znajduj zdjęcia po tym, co przedstawiają',
    findHelp: 'Możesz wtedy szukać na przykład „dzieci na plaży”, bez tagów i nazw.',
    modelLooks: (model) => `W tym celu ${model} ogląda każde zdjęcie, także nowe.`,
    paused: 'Nowe zdjęcia czekają, bo osoba, która to włączyła, nie zarządza już tą biblioteką.',
    switchOn: 'Włącz ponownie',
    switchOnProblem: 'Nie udało się włączyć szukania. Spróbuj ponownie.',
    noAnswer: (model) => `${model} w tej chwili nie odpowiada.`,
    fetching: (model) => `${model} jest jeszcze w drodze na ten komputer. Zacznie oglądać zdjęcia, gdy tylko tu będzie.`,
    ready: (count) => `Można znaleźć: ${photos(count)}.`,
    waiting: (count) => `Czeka: ${photos(count)}.`,
    failed: (count) => `Nie udało się: ${photos(count)}.`,
    retryProblem: 'Nie udało się ponowić próby. Odczekaj chwilę i spróbuj jeszcze raz.',
    which: (model) => `Które zdjęcia może dostawać ${model}?`,
    whichNext: (model) => `Nowym modelem galerii będzie ${model}. Które zdjęcia może dostawać?`,
    whichHelp: 'To usługa spoza galerii. Dostaje mniejszą kopię każdego zdjęcia i tekst każdego wyszukiwania.',
    whichHelpBoth: 'To usługa spoza galerii. Dostaje mniejszą kopię każdego zdjęcia i tekst każdego wyszukiwania. Może też opisywać zdjęcia, jeśli ktoś o to poprosi, i dostawać wtedy także ich daty, miejsca, foldery i tagi.',
    forbidden: 'Nie możesz o tym zdecydować. Być może zmieniła się Twoja rola albo folder. Załaduj stronę ponownie.',
    modelChanged: 'Galeria używa już innego modelu. Załaduj stronę ponownie.',
    loadProblem: 'Nie udało się wczytać ustawień szukania. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  },

  approvals: {
    title: (library) => `Usługi AI w bibliotece ${library}`,
    ownTitle: (library) => `Twoje foldery w bibliotece ${library} a usługi AI`,
    ownHelp: 'To usługa spoza galerii. Dostaje mniejszą kopię zdjęć, żeby można było szukać ich po tym, co przedstawiają, albo je opisywać. Do opisu może dostać także ich daty, miejsca, foldery i tagi.',
    which: (provider) => `Które zdjęcia może dostawać ${provider}?`,
    help: 'To usługa spoza galerii. Dostaje mniejszą kopię tych zdjęć, które ktoś chce przez nią opisać, i może dostać także ich daty, miejsca, foldery i tagi.',
    looksHelp: 'To usługa spoza galerii. Gdy ktoś poprosi ją o dokładniejsze obejrzenie wyników szukania, dostaje małą kopię najlepszych zdjęć i szukany tekst.',
    uploaded: 'Przesłane zdjęcia',
    otherFolder: 'Folder innej osoby',
    serverFolder: 'Folder na serwerze',
    accountFolder: (account, folder) => `${account}, ${folder ? `folder ${folder}` : 'wszystkie pliki'}`,
    ownerDecides: 'Może o tym zdecydować tylko osoba, do której należy folder.',
    managerDecides: 'Może o tym zdecydować tylko właściciel lub zarządzający biblioteką.',
    outdated: 'Od czasu Twojej zgody coś się zmieniło. Potwierdź ją ponownie.',
    forbidden: 'Nie możesz o tym zdecydować. Być może zmieniła się Twoja rola albo folder. Załaduj stronę ponownie.',
    gone: 'Ten dostawca nie jest już podłączony. Załaduj stronę ponownie.',
    loadProblem: 'Nie udało się wczytać zgód dla dostawców. Załaduj stronę ponownie.',
    problem: 'Nie udało się zapisać wyboru. Spróbuj ponownie.'
  },

  ai: {
    help: 'Dzięki modelowi można szukać zdjęć po tym, co przedstawiają, oraz automatycznie je opisywać i tagować. Galeria działa też bez niego.',
    loadProblem: 'Nie udało się wczytać dostawców AI. Załaduj stronę ponownie.',
    states: { ready: 'Działa', checking: 'Trwa sprawdzanie', unavailable: 'Nie działa' },
    forSearch: (model) => `${model}, do szukania`,
    forDescriptions: (model) => `${model}, do opisów`,
    forLooking: (model) => `${model}, do ponownego oglądania wyników szukania`,
    describesToo: 'Może też opisywać zdjęcia.',
    check: 'Sprawdź ponownie',
    checking: 'Sprawdzanie…',
    checkProblem: 'Nie udało się sprawdzić dostawcy. Spróbuj ponownie.',
    works: (provider) => `${provider} działa.`,
    change: 'Zmień',
    changeProblem: 'Nie udało się zapisać zmiany. Spróbuj ponownie.',
    testing: 'Sprawdzanie połączenia…',
    testingSpeed: 'Sprawdzanie połączenia i szybkości…',
    speed: {
      looks: (perSecond, photos, time) => `Zdjęcia na sekundę: ${few(perSecond)}. W ${time} obejrzy ich mniej więcej ${number(photos)}.`,
      search: (perSecond, time) => `Zdjęcia na sekundę: ${few(perSecond)}.${time ? ` Cała galeria zajmie mniej więcej ${time}.` : ''}`,
      loading: (time) => `Jeśli musi się najpierw uruchomić, trwa to dłużej o mniej więcej ${time}.`,
      unknown: 'Nie udało się sprawdzić szybkości. Bez tego nikt nie może wybrać tego modelu przy wyszukiwaniu.',
      test: 'Sprawdź szybkość',
      testing: 'Sprawdzanie szybkości…',
      problem: 'Nie udało się sprawdzić szybkości. Spróbuj ponownie.'
    },
    remove: 'Usuń',
    removeQuestion: (provider) => `Usunąć dostawcę ${provider}?`,
    removeHelp: 'Możesz go później podłączyć ponownie.',
    removeSearchHelp: 'Nikt nie będzie mógł szukać według treści, dopóki nie podłączysz go ponownie lub nie wybierzesz innego modelu.',
    removeProblem: 'Nie udało się usunąć dostawcy. Spróbuj ponownie.',
    removed: (provider) => `Usunięto dostawcę ${provider}.`,

    another: 'Podłącz kolejnego dostawcę',
    why: 'Aby zlecić opisywanie zdjęć albo szukać za pomocą innego modelu, podłącz własny model lub usługę w internecie.',
    connectTitle: 'Podłącz dostawcę',
    connect: 'Podłącz',
    connectProblem: 'Nie udało się podłączyć dostawcy. Spróbuj ponownie.',
    connected: (provider) => `Podłączono: ${provider}. Na razie widział tylko obrazki testowe. To Ty decydujesz, które zdjęcia dostanie.`,
    choices: {
      describing: ['Model, który opisuje zdjęcia', 'Dowolny model, który widzi obrazy i ma interfejs zgodny z OpenAI: w domu przez Ollamę, llama.cpp, LM Studio lub vLLM albo w internecie.'],
      google: ['Google Cloud', 'Gemini przez Vertex AI, do szukania, opisów i tagów. Google pobiera za to opłaty i dostaje zdjęcia, na które pozwolisz.'],
      looking: ['Model do ponownego oglądania', 'Dokładniej ogląda najlepsze wyniki szukania i układa je w lepszej kolejności. Małemu modelowi na karcie graficznej zajmuje to kilka sekund, także na innym komputerze, przez llama.cpp lub vLLM.'],
      search: ['Inny model do szukania', 'Dowolny model, który zamienia obrazy na wektory, przez llama.cpp lub serwer zgodny z OpenAI.']
    },
    name: 'Nazwa',
    address: 'Adres',
    lookingGuide: 'Jak go przygotować',
    addressHelp: 'Razem ze ścieżką, najczęściej /v1.',
    model: 'Nazwa modelu',
    itHas: (models) => `Ma takie modele: ${models}.`,
    interface: 'Interfejs',
    key: 'Klucz, jeśli jest potrzebny',
    newKey: 'Nowy klucz',
    keepKey: 'Pozostaw puste, aby zachować obecny',
    keyFile: 'Plik klucza konta usługi',
    keyFileHelp: 'Plik JSON z konsoli Google Cloud. Jest przechowywany w postaci zaszyfrowanej i nigdy nie będzie pokazany.',
    more: 'Więcej ustawień',
    atOnce: 'Zdjęcia naraz',
    atOnceHelp: 'Dla większości domowych komputerów odpowiednie jest jedno. Wynajęta usługa poradzi sobie z większą liczbą, do 16.',
    lookAtOnceHelp: 'Dla llama-server wystarczą dwa. vLLM może być szybszy przy większej liczbie, najwyżej 16.',
    wait: 'Najdłuższe oczekiwanie na odpowiedź, w sekundach',
    waitHelp: 'Komputer bez karty graficznej może potrzebować wielu minut na jedno zdjęcie.',
    tokens: 'Najdłuższa odpowiedź, w tokenach',
    tokensHelp: 'Model, który najpierw myśli, może potrzebować więcej. Ustaw mniej, jeśli usługa zgłasza, że to za dużo dla jej modelu.',
    extra: 'Dodatkowe pola w każdym zapytaniu, jako JSON',
    extraHelp: 'Niektóre modele najpierw długo myślą, a opisy rzadko są dzięki temu lepsze. W wielu z nich można to wyłączyć tak:',
    extraProblem: 'Dodatkowe pola muszą być obiektem JSON, w nawiasach klamrowych.',

    problems: {
      invalid_provider: 'Coś się tu nie zgadza. Adres musi zaczynać się od https:// lub http:// i nie może zawierać znaku zapytania.',
      provider_already_connected: 'Ten model jest już podłączony.',
      provider_unreachable: 'Pod tym adresem nic nie odpowiada. Sprawdź pisownię i to, czy usługa działa.',
      provider_wrong_address: 'Pod tym adresem coś odpowiada, ale nie jest to model. Często brakuje ścieżki, na przykład /v1.',
      provider_certificate: 'Usługa nie ma ważnego certyfikatu dla tego adresu.',
      provider_insecure_address: 'Ten adres prowadzi do internetu bez szyfrowania. Użyj adresu, który zaczyna się od https://',
      provider_rejected_key: 'Dostawca nie przyjmuje tego klucza.',
      provider_model_not_found: 'Dostawca nie ma modelu o tej nazwie.',
      provider_no_images: 'Ten model odpowiada, ale nie widzi obrazów.',
      provider_unusable_answers: 'Ten model odpowiada, ale w sposób, którego galeria nie może użyć. Lepszy może być większy model albo taki, który nie myśli przed odpowiedzią.',
      provider_model_changed: 'Pod tą nazwą odpowiada teraz inny model. Jeśli model został wpisany przez Ciebie, zapisz dostawcę ponownie, aby go używać. W przeciwnym razie przywróć poprzedni model albo połącz inny.',
      provider_changed: 'Ktoś inny właśnie zmienił tego dostawcę. Załaduj stronę ponownie, aby zobaczyć obecny stan.',
      provider_not_found: 'Ten dostawca nie jest już podłączony. Załaduj stronę ponownie.',
      provider_failed: 'Dostawca odpowiedział błędem. Spróbuj później.',
      credential_required: 'Wpisz klucz ponownie. Jest wysyłany tylko pod adres, dla którego go zapisano.'
    },

    searchTitle: 'Którego modelu ma używać szukanie?',
    former: 'Poprzedni model',
    inUse: (model) => `${model}, obecnie w użyciu`,
    changing: (model, { ready, waiting, failed }) =>
      `${model} ogląda zdjęcia. Gotowe: ${number(ready)}, pozostało: ${number(waiting)}${failed ? `, nie udało się: ${number(failed)}` : ''}.`,
    until: (model) => `Dopóki nie pozna wszystkich, na wyszukiwania odpowiada ${model}.`,
    toAllow: (libraries) =>
      `Biblioteki, które nie pozwoliły mu jeszcze na dostęp do zdjęć: ${number(libraries)}. Dopóki tak jest, a szukanie jest tam włączone, model się nie zmieni.`,
    changeModel: 'Zmień model',
    stay: (model) => `Zostań przy ${model}`,
    searchProblem: 'Nie udało się zmienić modelu. Spróbuj ponownie.',

    toSearch: 'Ustawienia szukania w bibliotekach',
    toDescriptions: 'Opisz zdjęcia',

    own: {
      title: 'Znajduj zdjęcia po tym, co przedstawiają',
      help: 'Szukaj na przykład „dzieci na plaży”, bez tagów i nazw. W tym celu model SigLIP 2 ogląda każde zdjęcie jeden raz. Działa na tym komputerze i żadne zdjęcie go nie opuszcza.',
      which: 'W których bibliotekach?',
      noLibrary: 'Nie zarządzasz żadną biblioteką. Szukanie włączy tam potem właściciel lub osoba zarządzająca.',
      size: (megabytes) => `Galeria pobiera model z GitHuba jeden raz, ${number(megabytes)} MB.`,
      time: (count, time) => (time ? `Do obejrzenia: ${photos(count)}. Potrwa to mniej więcej ${time}, w tle i od najnowszych.` : ''),
      other: (model) => `Dopóki nie wybierzesz tu tego modelu, na wyszukiwania odpowiada ${model}.`,
      start: 'Ustaw to wyszukiwanie',
      starting: 'Ustawianie…',
      startProblem: 'Nie udało się ustawić modelu. Spróbuj ponownie.',
      libraryProblem: 'Nie zarządzasz już jedną z tych bibliotek. Załaduj stronę ponownie.',
      loadProblem: 'Nie udało się sprawdzić, czy galeria ma własny model. Załaduj stronę ponownie.',
      onTheWay: (here, all) => `Model jest w drodze: ${number(here)} z ${number(all)} MB.`,
      goesOn: 'Potem obejrzy Twoje zdjęcia. Możesz zamknąć tę stronę, galeria poradzi sobie bez niej.',
      progress: 'Ile modelu już tu jest',
      stop: 'Zatrzymaj',
      ready: 'SigLIP 2 ogląda w tym celu Twoje zdjęcia. Działa na tym komputerze i żadne zdjęcie go nie opuszcza.',
      here: 'Na tym komputerze',
      removeQuestion: 'Usunąć SigLIP 2?',
      removeHelp: 'To, co wie o Twoich zdjęciach, zostanie i przyda się, jeśli pobierzesz go ponownie.',
      removeProblem: 'Nie udało się usunąć modelu. Spróbuj ponownie.',
      problems: {
        no_connection: 'Galeria nie może teraz połączyć się z GitHubem, gdzie znajduje się model. Sama spróbuje ponownie.',
        no_room: 'Na dysku galerii jest za mało miejsca na model.',
        damaged: 'Model dotarł uszkodzony. Spróbuj ponownie.',
        not_possible: 'Ten model nie działa na tym komputerze. Poniżej możesz podłączyć inny.',
        not_saved: 'Galeria nie może zapisać modelu. Folder na modele musi pozwalać na zapis, a więcej mówi dziennik serwera.'
      }
    }
  }
};
