# Подача `SDM-Link` в IETF (Internet-Draft / RFC) и IANA

В репозитории подготовлен полный комплект для официальной стандартизации протокола `SDM-Link v1`:

1. **[`draft-sholokhov-sdmlink-00.md`](draft-sholokhov-sdmlink-00.md)** — текст спецификации на английском языке в официальном формате **`kramdown-rfc` v3 (RFC 7991)** с нормативными требованиями BCP 14 (`MUST`/`SHOULD`/`MAY`), 32-битными ASCII-диаграммами пакетов, разделом совместимости с **RFC 8085 (UDP Usage Guidelines + 3s Circuit Breaker)**, **Security Considerations** и шаблоном **IANA Considerations (RFC 6335)**.
2. **[`SPEC-LICENSE-OWFa-1.0.md`](SPEC-LICENSE-OWFa-1.0.md)** — декларация патентной чистоты (Royalty-Free Non-Assertion), позволяющая любым коммерческим и open-source проектам внедрять протокол без юридических рисков.
3. **Встроенный валидатор соответствия RFC (`--verify-sdm-link`)** в [`internal/sdmlink/compliance.go`](../internal/sdmlink/compliance.go) — автоматический 7-этапный аудит любого стороннего приёмника (использует беззвучные `0x00` тестовые векторы).

---

## Шаг 1. Сборка официального XML / TXT / HTML для IETF Datatracker

Перед подачей замените контактный `email` в шапке [`draft-sholokhov-sdmlink-00.md`](draft-sholokhov-sdmlink-00.md) на ваш реальный адрес (например, на домене `sdm-lab.org`).

Установите стандартные утилиты IETF (`kramdown-rfc` и `xml2rfc`):

```bash
gem install kramdown-rfc
pip3 install xml2rfc
```

Скомпилируйте черновик в XML v3 (RFC 7991), текстовый RFC и HTML:

```bash
kdrfc -3 docs/draft-sholokhov-sdmlink-00.md
# Создаст docs/draft-sholokhov-sdmlink-00.xml и .txt
xml2rfc --html docs/draft-sholokhov-sdmlink-00.xml
```

Загрузите полученный `.xml` на **IETF Datatracker Submission Tool**:
- URL: https://datatracker.ietf.org/submit/
- После подтверждения по e-mail документ сразу получает публичный статус и постоянную ссылку `https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/`.
- Для продвижения в статус **Informational RFC** отправьте письмо со ссылкой на опубликованный драфт редактору независимого потока (**Independent Submissions Editor**: `rfc-ise@rfc-editor.org`).

---

## Шаг 2. Бесплатная регистрация сервиса `sdmlink` в IANA (RFC 6335)

Имя сервиса `_sdmlink._tcp` / `_sdmlink._udp` без требования дефицитного фиксированного порта регистрируется в IANA по упрощённой процедуре **First Come, First Served**:

- Форма заявки: https://www.iana.org/form/ports-services
- Поля для заполнения уже готовы в секции **9. IANA Considerations** файла [`draft-sholokhov-sdmlink-00.md`](draft-sholokhov-sdmlink-00.md):
  - **Service Name:** `sdmlink`
  - **Transport Protocol(s):** `TCP`, `UDP`
  - **Port Number:** *(оставить пустым — порт анонсируется динамически через DNS-SD `SRV` и SSDP `X-SDM-LINK`)*
  - **Description:** `SDM-Link Isochronous PCM and 1-Bit DSD Audio Transport`
  - **Reference:** ссылка на ваш `draft-sholokhov-sdmlink-00` или GitHub-репозиторий.

---

## Шаг 3. Проверка совместимости любой реализации (`Compliance Suite`)

Любой разработчик приёмника `SDM-Link` (на C++, Rust, Go, STM32/ESP32, FPGA) проверяет свой девайс одной командой:

```bash
# По явному IP:порту или через SSDP автопоиск ('auto'):
./dist/sdm-ctl --verify-sdm-link auto
```
