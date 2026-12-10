# ytm-alice 0.7.8

## Изменения

- Служба автоматически запускается заново после падения. Если она падает
  повторно, пауза между запусками растёт с 2 секунд до минуты.
  Одновременные команды запуска не создают дубликатов, а `daemon stop`
  прекращает перезапуски. [PR #39](https://github.com/SPAWNRYS-ban/ytm-alice/pull/39)
- В веб-панели и документации уточнили условия входа через YouTube TV:
  метка Explicit сама по себе не требует cookies. Они нужны, когда YouTube
  требует вход или подтверждение возраста для воспроизведения.
  [Issue #27](https://github.com/SPAWNRYS-ban/ytm-alice/issues/27)
- Из основной ветки вошло исправление обработки отказа Алисы при голосовом
  запросе музыки в режиме `youtube_only`.
  [PR #38](https://github.com/SPAWNRYS-ban/ytm-alice/pull/38)

Автовосстановление и ручную остановку проверили на Лайт 1 в kuyase.
Работа облачных голосовых сценариев и устранение жалобы на подписку
на физической Мини 1 в этом выпуске не подтверждены.
[Issue #28](https://github.com/SPAWNRYS-ban/ytm-alice/issues/28) остаётся открытым.

Спасибо участникам [PR #39](https://github.com/SPAWNRYS-ban/ytm-alice/pull/39)
за супервизор и **@Lykoi18** за исправление голосового перехвата.

## Обновление

Установите пакет для своей модели. Настройки, очередь и аккаунт сохраняются.
Пример для Лайт 1:

```sh
/data/yam/bin/ytm-alice daemon stop
yam install --yes ytm-alice-0.7.8-yandexmicro.yampkg
/data/yam/bin/ytm-alice daemon install
```

[Матрица моделей](KUYASE-MATRIX.md) · [Изменения с 0.7.7](https://github.com/SPAWNRYS-ban/ytm-alice/compare/v0.7.7...v0.7.8)
