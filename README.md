# OpenBao Backup Bot

Автоматизированный инструмент для создания резервных копий OpenBao (Vault-совместимый) с загрузкой в S3-совместимое хранилище, уведомлениями в Telegram, метриками для Prometheus и планировщиком по дням месяца.

## Возможности

- ✅ Создание `raft` снапшотов OpenBao через `bao operator raft snapshot save`
- ✅ Работа в локальном режиме или через SSH на удалённом хосте
- ✅ Автоматическое распечатывание (unseal) OpenBao при необходимости
- ✅ Загрузка снапшотов в S3/MinIO хранилище
- ✅ Гибкая очистка старых бэкапов по политике: `age | count | disabled`, поддержка `dry_run`
- ✅ Планировщик бэкапов по дням месяца (`days_of_month`)
- ✅ Уведомления в Telegram с форматированием (жирный заголовок, подробности)
- ✅ Метрики для Prometheus (через textfile для node-exporter)
- ✅ Повторные попытки при сбоях (настраиваемое количество попыток)
- ✅ Логирование в файл и стандартный вывод

## Требования

- Go 1.24+ (для сборки)
- Доступ к Kubernetes API и `kubectl`:
  - **Локальный режим**: `kubectl` должен быть доступен в PATH, корректный `kubeconfig`
  - **SSH-режим**: `kubectl` должен быть установлен на удалённом хосте
- Токен OpenBao с правами на создание снапшотов:
  - Политика должна включать доступ к `sys/storage/raft/snapshot` (например, `read`/`sudo`)
- Доступ к S3/MinIO хранилищу
- Telegram Bot Token и Chat ID (для уведомлений)

## Установка и сборка

### Локальная сборка

```bash
go mod download
go build -o openbao-backup-bot
```

### Сборка Docker-образа

```bash
docker build -t openbao-backup-bot:latest .
```

## Запуск

### Локально

```bash
./openbao-backup-bot ./config.yaml
```

### В Docker

```bash
docker run --rm \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  --name openbao-backup-bot \
  openbao-backup-bot:latest
```

**Примечание**: Если используете локальный режим без SSH внутри контейнера, образу понадобится `kubectl`. Актуализируйте `Dockerfile` под ваш случай или используйте базовый образ с предустановленным `kubectl`.

## Конфигурация

Создайте файл `config.yaml` на основе примера `config.yaml.example`. **Важно**: замените все плейсхолдеры на реальные значения.

```bash
cp config.yaml.example config.yaml
# Отредактируйте config.yaml и укажите реальные значения
```

```yaml
# OpenBao Configuration
openbao:
  url: "http://YOUR_OPENBAO_HOST:PORT"
  token: "YOUR_OPENBAO_TOKEN"
  timeout: 30
  verify_ssl: false
  unseal_keys:
    - "YOUR_UNSEAL_KEY_1"
    - "YOUR_UNSEAL_KEY_2"
    - "YOUR_UNSEAL_KEY_3"

# S3 Storage Configuration
s3:
  endpoint: "http://YOUR_S3_ENDPOINT:PORT"
  bucket: "YOUR_BUCKET_NAME"
  access_key: "YOUR_S3_ACCESS_KEY"
  secret_key: "YOUR_S3_SECRET_KEY"
  secure: true
  verify_ssl: true
  folder: "openbao"

# Backup Settings
backup:
  prefix: "openbao"
  retention_days: 90         # используется как возраст, если cleanup.mode не задан
  attempts: 5                 # количество попыток при ошибке
  data_dir: "/var/lib/openbao/data"
  service_name: "openbao"
  backup_user: "openbao"
  temp_dir: "/tmp"
  days_of_month: [1, 15, 20] # дни месяца для автоматического запуска
  cleanup:
    mode: age        # age | count | disabled
    age_days: 90     # для mode=age; если 0, берётся retention_days
    keep_last: 12    # для mode=count — хранить N последних
    dry_run: false   # true = только лог, без удаления

# Telegram Notifications
telegram:
  bot_token: "YOUR_TELEGRAM_BOT_TOKEN"
  chat_id: YOUR_CHAT_ID

# Monitoring
monitoring:
  prometheus_push_gateway: "http://YOUR_PROMETHEUS_GATEWAY:PORT/"
  node_exporter_textfile: "/tmp/openbao_backup.prom"

# Kubernetes Configuration
kubernetes:
  namespace: "openbao"
  pod_name: "openbao-0"
  container_name: "openbao"
  kubeconfig: "/path/to/your/kubeconfig"  # опционально
  context: ""                              # опционально

# Remote Host Configuration
remote_host:
  hostname: "YOUR_REMOTE_HOST"  # Имя или IP удаленного хоста
  port: 22                       # SSH порт
  username: "YOUR_SSH_USERNAME"  # Пользователь для подключения
  #key_path: "/path/to/ssh/key"   # Путь к SSH ключу (альтернатива паролю)
  password: "YOUR_SSH_PASSWORD"  # Альтернатива: пароль
  use_ssh: true                  # Включить SSH режим
```

### Пояснения по ключевым настройкам

#### OpenBao
- `openbao.url`: URL вашего OpenBao сервера
- `openbao.token`: Токен с правами на эндпоинт `sys/storage/raft/snapshot`
- `openbao.unseal_keys`: Ключи для распечатывания (используются первые 3)

#### Backup
- `backup.days_of_month`: Список дней месяца для автоматического запуска. Процесс работает как демон и запустит бэкап один раз в указанный день
- `backup.cleanup`:
  - `mode=age`: удаляет объекты старше `age_days` (или `retention_days`, если `age_days`=0)
  - `mode=count`: сортирует по дате, оставляет `keep_last` самых новых, остальные удаляет
  - `mode=disabled`: очистка выключена
  - `dry_run=true`: только логирует, без реального удаления

#### Remote Host
- `remote_host.use_ssh=true`: `kubectl` выполняется на удалённом хосте по SSH; бинарник скачивает файл через SSH и загружает в S3
- `remote_host.key_path` или `remote_host.password`: используйте один из методов аутентификации

## Политика OpenBao для снапшотов

Создайте политику с правами на снапшоты:

```hcl
path "sys/storage/raft/snapshot" {
  capabilities = ["read", "sudo"]
}
```

Примените политику и создайте токен, затем укажите его в `openbao.token`.

## Режимы работы

### Режим планировщика (демон)

Если в конфиге заданы `days_of_month`, процесс переходит в режим демона и ждёт наступления нужной даты:

```bash
./openbao-backup-bot ./config.yaml
```

Процесс будет проверять текущую дату каждую минуту и запускать бэкап в указанные дни месяца.

### Одноразовый запуск

Если `days_of_month` не заданы или пусты, бот выполнит бэкап один раз и завершит работу. Это удобно для:
- Ручного запуска
- CI/CD пайплайнов
- Тестирования

## Формат уведомления в Telegram

Уведомления отправляются с форматированием HTML:
- Заголовок жирный с эмодзи (✅ успех, ⚠️ предупреждение, ❌ ошибка)
- Остальной текст обычный
- Включает время, длительность и размер бэкапа

Пример:
```
✅ OpenBao backup completed successfully
Filename: openbao_2025-09-15_12-09-30.bak

Time: 2025-09-15T12:09:30+03:00
Duration: 0.00 seconds
Size: 17506 bytes
```

## Метрики Prometheus (textfile)

Бот пишет файл с метриками в `monitoring.node_exporter_textfile`:

- `openbao_backup_status{user="..."}`: 0 — успех, 1 — ошибка
- `openbao_backup_duration_seconds{user="..."}`: длительность бэкапа в секундах
- `openbao_backup_size_bytes{user="..."}`: размер бэкапа в байтах

Убедитесь, что node-exporter сконфигурирован на чтение этой директории.

## Логи

Логи записываются в:
- Стандартный вывод (stdout)
- Файл: `./openbao_backup.log`

## Траблшутинг

### 403 Permission Denied на снапшоте

- Проверьте политику токена (`sys/storage/raft/snapshot`)
- Убедитесь, что `BAO_TOKEN` действительно попадает в окружение контейнера при `kubectl exec`

### `bash: bao: command not found`

- В SSH-режиме `bao` должен быть установлен внутри OpenBao-пода
- Команда вызывается внутри контейнера pod'а через `kubectl exec`

### Ошибки S3

- Проверьте endpoint, bucket и креды
- Для self-signed сертификатов установите `verify_ssl: false`

### Ошибки SSH подключения

- Проверьте доступность хоста и порт
- Убедитесь, что SSH ключ или пароль корректны
- Проверьте права доступа к SSH ключу (должен быть `chmod 600`)

### Ошибки Kubernetes

- Убедитесь, что `kubectl` доступен и настроен
- Проверьте namespace и имя pod'а
- В SSH-режиме `kubectl` должен быть доступен на удалённом хосте

## Безопасность

⚠️ **Важно**: Файл `config.yaml` содержит чувствительную информацию (токены, пароли, ключи). 

- Не коммитьте `config.yaml` с реальными данными в репозиторий
- Используйте переменные окружения или секреты (например, Kubernetes Secrets)
- Ограничьте права доступа к файлу конфигурации (`chmod 600 config.yaml`)
- Рассмотрите использование SSH ключей вместо паролей

## Лицензия

MIT
