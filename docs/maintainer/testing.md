# Проверка кандидата

В чистой доверенной копии под Linux запусти из корня:

```sh
python3 -B -m unittest discover -s tools/maintainer
python3 tools/maintainer/preflight.py --mark
```

В другой сессии с тем же YTM_KUYASE_HOME повтори
`python3 tools/maintainer/preflight.py --verify "$MARKER"`, подставив в MARKER
значение marker из первого отчёта. Это случайная метка без секретов.
Код 1 означает, что есть препятствие. Проверь missing, user_service и marker_found.
Свободное место сравни с размером распакованных образов. Утилита создаёт
временную службу true и проверяет запись. Она не доказывает доступность сети,
загрузку ВМ или воспроизведение.

При успехе выполни bootstrap и импорт чистой Лайт 1 по [инструкции](../KUYASE.md).
Используй только приватное хранилище для образов. Запусти по одной модели,
начиная с yandexmicro, затем yandexmini2 и остальных профилей.

```sh
python3 tools/kuyase/lab.py start yandexmicro --clean
python3 tools/kuyase/lab.py deploy yandexmicro "$PACKAGE"
python3 tools/kuyase/lab.py smoke yandexmicro
python3 tools/kuyase/lab.py stop yandexmicro
```

PACKAGE указывает на проверенный пакет для данного профиля. Останавливай
запущенную тестом ВМ и при ошибке. Проверку сохранения настроек выполняй
отдельно без --clean на выделенной копии данных.

Из source запусти `go test ./...` и `go vet ./...`. Сверь остальные задания
с .github/workflows/ci.yml. Для PR #41 проверь полный поток дольше 45 секунд,
переход при повторе и отключение повтора, сохранение сессии при 403,
голосовое управление youtube_only и восстановление исходной оценки трека
на тестовом аккаунте. Не подключай аккаунт к непроверенному коду.
Отдельно фиксируй синтетические тесты, эмуляцию и физическое устройство.
