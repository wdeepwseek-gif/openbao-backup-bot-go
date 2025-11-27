package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

// Config структура для конфигурации из YAML
type Config struct {
	OpenBao struct {
		URL       string   `yaml:"url"`
		Token     string   `yaml:"token"`
		Timeout   int      `yaml:"timeout"`
		VerifySSL bool     `yaml:"verify_ssl"`
		UnsealKeys []string `yaml:"unseal_keys"`
	} `yaml:"openbao"`
	
	S3 struct {
		Endpoint  string `yaml:"endpoint"`
		Bucket    string `yaml:"bucket"`
		AccessKey string `yaml:"access_key"`
		SecretKey string `yaml:"secret_key"`
		Secure    bool   `yaml:"secure"`
		VerifySSL bool   `yaml:"verify_ssl"`
		Folder    string `yaml:"folder"`
	} `yaml:"s3"`
	
	Backup struct {
		Prefix        string `yaml:"prefix"`
		RetentionDays int    `yaml:"retention_days"`
		Attempts      int    `yaml:"attempts"`
		DataDir       string `yaml:"data_dir"`
		ServiceName   string `yaml:"service_name"`
		BackupUser    string `yaml:"backup_user"`
		TempDir       string `yaml:"temp_dir"`
		DaysOfMonth   []int  `yaml:"days_of_month"`
		Cleanup       struct {
			Mode     string `yaml:"mode"`      // age | count | disabled
			AgeDays  int    `yaml:"age_days"`  // для mode=age
			KeepLast int    `yaml:"keep_last"` // для mode=count
			DryRun   bool   `yaml:"dry_run"`
		} `yaml:"cleanup"`
	} `yaml:"backup"`
	
	Telegram struct {
		BotToken string `yaml:"bot_token"`
		ChatID   int64  `yaml:"chat_id"`
	} `yaml:"telegram"`
	
	Monitoring struct {
		PrometheusPushGateway string `yaml:"prometheus_push_gateway"`
		NodeExporterTextfile  string `yaml:"node_exporter_textfile"`
	} `yaml:"monitoring"`

	Kubernetes struct {
		Namespace     string `yaml:"namespace"`
		PodName       string `yaml:"pod_name"`
		ContainerName string `yaml:"container_name"`
		Kubeconfig    string `yaml:"kubeconfig"`
		Context       string `yaml:"context"`
	} `yaml:"kubernetes"`

	// Новые настройки для удаленного хоста
	RemoteHost struct {
		Hostname    string `yaml:"hostname"`
		Port        int    `yaml:"port"`
		Username    string `yaml:"username"`
		KeyPath     string `yaml:"key_path"`
		Password    string `yaml:"password"` // Альтернатива ключу
		UseSSH      bool   `yaml:"use_ssh"`
	} `yaml:"remote_host"`
}

// OpenBaoBackup основной структура бота
type OpenBaoBackup struct {
	StartTime      time.Time
	BackupStatus   string
	BackupSize     int64
	BackupFilename string
	Duration       time.Duration
	TempDir        string
	CurrentUser    string
	Config         Config
	TelegramBot    *tgbotapi.BotAPI
	SSHClient      *ssh.Client
}

// NewOpenBaoBackup создает новый экземпляр бота
func NewOpenBaoBackup(configPath string) (*OpenBaoBackup, error) {
	config, err := loadConfig(configPath)
	if err != nil {
		return nil, err
	}

	currentUser := os.Getenv("USER")
	if currentUser == "" {
		currentUser = "unknown"
	}

	tempDir, err := os.MkdirTemp("", "openbao_backup")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir: %v", err)
	}

	backup := &OpenBaoBackup{
		StartTime:    time.Now(),
		BackupStatus: "success",
		TempDir:      tempDir,
		CurrentUser:  currentUser,
		Config:       config,
	}

	// Инициализируем Telegram бота
	if err := backup.initTelegramBot(); err != nil {
		log.Printf("Warning: Failed to initialize Telegram bot: %v", err)
	}

	// Инициализируем SSH соединение если нужно
	if config.RemoteHost.UseSSH {
		if err := backup.initSSH(); err != nil {
			return nil, fmt.Errorf("failed to initialize SSH: %v", err)
		}
	}

	return backup, nil
}

// initTelegramBot инициализирует Telegram бота
func (b *OpenBaoBackup) initTelegramBot() error {
	if b.Config.Telegram.BotToken == "" {
		return fmt.Errorf("telegram bot token not configured")
	}

	bot, err := tgbotapi.NewBotAPI(b.Config.Telegram.BotToken)
	if err != nil {
		return fmt.Errorf("failed to create telegram bot: %v", err)
	}

	b.TelegramBot = bot
	log.Printf("Telegram bot authorized on account %s", bot.Self.UserName)
	return nil
}

// initSSH инициализирует SSH соединение с удаленным хостом
func (b *OpenBaoBackup) initSSH() error {
	if !b.Config.RemoteHost.UseSSH {
		return nil
	}

	var authMethods []ssh.AuthMethod

	// Используем ключ SSH если указан
	if b.Config.RemoteHost.KeyPath != "" {
		key, err := os.ReadFile(b.Config.RemoteHost.KeyPath)
		if err != nil {
			return fmt.Errorf("failed to read SSH key: %v", err)
		}

		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return fmt.Errorf("failed to parse SSH key: %v", err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	// Используем пароль если указан
	if b.Config.RemoteHost.Password != "" {
		authMethods = append(authMethods, ssh.Password(b.Config.RemoteHost.Password))
	}

	if len(authMethods) == 0 {
		return fmt.Errorf("no SSH authentication method provided")
	}

	// Настройки SSH клиента
	sshConfig := &ssh.ClientConfig{
		User:            b.Config.RemoteHost.Username,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         30 * time.Second,
	}

	port := b.Config.RemoteHost.Port
	if port == 0 {
		port = 22 // Порт по умолчанию
	}

	// Устанавливаем соединение
	client, err := ssh.Dial("tcp", fmt.Sprintf("%s:%d", b.Config.RemoteHost.Hostname, port), sshConfig)
	if err != nil {
		return fmt.Errorf("failed to dial SSH: %v", err)
	}

	b.SSHClient = client
	log.Printf("SSH connection established to %s", b.Config.RemoteHost.Hostname)
	return nil
}

// executeRemoteCommand выполняет команду на удаленном хосте через SSH
func (b *OpenBaoBackup) executeRemoteCommand(command string) (string, error) {
	if !b.Config.RemoteHost.UseSSH {
		return "", fmt.Errorf("SSH not configured")
	}

	session, err := b.SSHClient.NewSession()
	if err != nil {
		return "", fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer session.Close()

	output, err := session.CombinedOutput(command)
	if err != nil {
		return string(output), fmt.Errorf("command failed: %v, output: %s", err, string(output))
	}

	return string(output), nil
}

// copyFromRemote копирует файл с удаленного хоста через SCP
func (b *OpenBaoBackup) copyFromRemote(remotePath, localPath string) error {
	if !b.Config.RemoteHost.UseSSH {
		return fmt.Errorf("SSH not configured")
	}

	session, err := b.SSHClient.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer session.Close()

	// Создаем локальный файл
	localFile, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer localFile.Close()

	// Запускаем команду для копирования файла
	cmd := fmt.Sprintf("cat %s", remotePath)
	remoteOutput, err := session.Output(cmd)
	if err != nil {
		return fmt.Errorf("failed to read remote file: %v", err)
	}

	// Записываем содержимое в локальный файл
	if _, err := localFile.Write(remoteOutput); err != nil {
		return fmt.Errorf("failed to write local file: %v", err)
	}

	return nil
}

// CheckVaultStatus проверяет статус vault на удаленном хосте
func (b *OpenBaoBackup) CheckVaultStatus() (bool, error) {
	if b.Config.RemoteHost.UseSSH {
		// Проверяем статус через SSH
		output, err := b.executeRemoteCommand("curl -s " + b.Config.OpenBao.URL + "/v1/sys/health")
		if err != nil {
			return false, fmt.Errorf("failed to check vault status via SSH: %v", err)
		}

		var result map[string]interface{}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			return false, fmt.Errorf("failed to parse vault response: %v", err)
		}

		sealed, ok := result["sealed"].(bool)
		if !ok {
			return false, fmt.Errorf("invalid response from vault")
		}

		return sealed, nil
	}

	// Локальная проверка (оригинальный код)
	url := fmt.Sprintf("%s/v1/sys/health", b.Config.OpenBao.URL)
	client := &http.Client{
		Timeout: time.Duration(b.Config.OpenBao.Timeout) * time.Second,
	}

	resp, err := client.Get(url)
	if err != nil {
		return false, fmt.Errorf("vault status check failed: %v", err)
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, fmt.Errorf("failed to parse vault response: %v", err)
	}

	sealed, ok := result["sealed"].(bool)
	if !ok {
		return false, fmt.Errorf("invalid response from vault")
	}

	return sealed, nil
}

// UnsealVault распечатывает vault на удаленном хосте
func (b *OpenBaoBackup) UnsealVault() error {
	if len(b.Config.OpenBao.UnsealKeys) == 0 {
		return fmt.Errorf("no unseal keys provided")
	}

	if b.Config.RemoteHost.UseSSH {
		// Распечатываем через SSH
		for i, key := range b.Config.OpenBao.UnsealKeys {
			if i >= 3 { // Используем максимум 3 ключа
				break
			}

			command := fmt.Sprintf("curl -s -X POST -d '{\"key\": \"%s\"}' %s/v1/sys/unseal", key, b.Config.OpenBao.URL)
			_, err := b.executeRemoteCommand(command)
			if err != nil {
				log.Printf("Unseal attempt %d failed: %v", i+1, err)
				continue
			}

			log.Printf("Applied unseal key %d/%d via SSH", i+1, min(3, len(b.Config.OpenBao.UnsealKeys)))
		}
	} else {
		// Локальное распечатывание (оригинальный код)
		client := &http.Client{
			Timeout: time.Duration(b.Config.OpenBao.Timeout) * time.Second,
		}

		keysToUse := b.Config.OpenBao.UnsealKeys
		if len(keysToUse) > 3 {
			keysToUse = keysToUse[:3]
		}

		for i, key := range keysToUse {
			url := fmt.Sprintf("%s/v1/sys/unseal", b.Config.OpenBao.URL)
			data := strings.NewReader(fmt.Sprintf(`{"key": "%s"}`, key))

			resp, err := client.Post(url, "application/json", data)
			if err != nil {
				log.Printf("Unseal attempt %d failed: %v", i+1, err)
				continue
			}
			resp.Body.Close()

			if resp.StatusCode == 200 {
				log.Printf("Applied unseal key %d/%d", i+1, len(keysToUse))
			}
		}
	}

	// Проверяем статус после распечатывания
	sealed, err := b.CheckVaultStatus()
	if err != nil {
		return err
	}
	if sealed {
		return fmt.Errorf("failed to unseal vault")
	}

	return nil
}

// CreateSnapshot создает снапшот через OpenBao Operator на удаленном хосте
func (b *OpenBaoBackup) CreateSnapshot() ([]byte, error) {
	if b.Config.RemoteHost.UseSSH {
		// Создаём снапшот внутри пода на удалённом хосте через kubectl, затем копируем его на удалённый хост и скачиваем по SSH
		nowTs := time.Now().Unix()
		podSnapshotPath := fmt.Sprintf("/tmp/openbao_snapshot_%d.bak", nowTs)
		remoteTempPath := fmt.Sprintf("/tmp/openbao_snapshot_%d.bak", nowTs)

		// 1) Создать снапшот внутри пода
		createCmd := fmt.Sprintf(
			"kubectl exec -n %s %s -- sh -c 'export BAO_TOKEN=%s; bao operator raft snapshot save %s'",
			b.Config.Kubernetes.Namespace,
			b.Config.Kubernetes.PodName,
			b.Config.OpenBao.Token,
			podSnapshotPath,
		)
		if output, err := b.executeRemoteCommand(createCmd); err != nil {
			return nil, fmt.Errorf("failed to create snapshot on remote pod via SSH: %v, output: %s", err, output)
		}
		log.Printf("Snapshot created in pod at %s", podSnapshotPath)

		// 2) Скопировать файл из пода на удалённый хост
		copyOutCmd := fmt.Sprintf(
			"kubectl cp %s/%s:%s %s",
			b.Config.Kubernetes.Namespace,
			b.Config.Kubernetes.PodName,
			podSnapshotPath,
			remoteTempPath,
		)
		if output, err := b.executeRemoteCommand(copyOutCmd); err != nil {
			// Пытаемся почистить временный файл в поде
			b.executeRemoteCommand(fmt.Sprintf("kubectl exec -n %s %s -- sh -c 'rm -f %s'", b.Config.Kubernetes.Namespace, b.Config.Kubernetes.PodName, podSnapshotPath))
			return nil, fmt.Errorf("failed to copy snapshot from pod to remote host: %v, output: %s", err, output)
		}

		// 3) Удалить временный файл в поде
		b.executeRemoteCommand(fmt.Sprintf("kubectl exec -n %s %s -- sh -c 'rm -f %s'", b.Config.Kubernetes.Namespace, b.Config.Kubernetes.PodName, podSnapshotPath))

		// 4) Скопировать файл с удалённого хоста на локальную машину
		localSnapshotPath := filepath.Join(b.TempDir, "openbao_snapshot.bak")
		if err := b.copyFromRemote(remoteTempPath, localSnapshotPath); err != nil {
			// Чистим временный файл на удалённом хосте
			b.executeRemoteCommand("rm -f " + remoteTempPath)
			return nil, fmt.Errorf("failed to copy snapshot from remote host via SSH: %v", err)
		}

		// 5) Удалить временный файл на удалённом хосте
		b.executeRemoteCommand("rm -f " + remoteTempPath)

		// 6) Прочитать локальный файл и вернуть данные
		data, err := os.ReadFile(localSnapshotPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read snapshot file: %v", err)
		}

		log.Printf("Snapshot successfully downloaded: %d bytes", len(data))
		return data, nil
	}

	// Оригинальный код для локального выполнения
	tempSnapshotPath := fmt.Sprintf("/tmp/openbao_snapshot_%d.bak", time.Now().Unix())
	
	cmdArgs := []string{
		"exec",
		"-it",
		b.Config.Kubernetes.PodName,
		"-n", b.Config.Kubernetes.Namespace,
		"--",
		"sh", "-c",
		fmt.Sprintf("export BAO_TOKEN=%s && bao operator raft snapshot save %s", 
			b.Config.OpenBao.Token, tempSnapshotPath),
	}

	if b.Config.Kubernetes.Kubeconfig != "" {
		cmdArgs = append([]string{"--kubeconfig", b.Config.Kubernetes.Kubeconfig}, cmdArgs...)
	}

	if b.Config.Kubernetes.Context != "" {
		cmdArgs = append([]string{"--context", b.Config.Kubernetes.Context}, cmdArgs...)
	}

	cmd := exec.Command("kubectl", cmdArgs...)
	cmd.Stdin = os.Stdin
	
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("failed to create snapshot: %v, output: %s", err, string(output))
	}

	log.Printf("Snapshot created successfully in pod: %s", tempSnapshotPath)

	localSnapshotPath := filepath.Join(b.TempDir, "openbao_snapshot.bak")
	copyArgs := []string{
		"cp",
		fmt.Sprintf("%s/%s:%s", b.Config.Kubernetes.Namespace, b.Config.Kubernetes.PodName, tempSnapshotPath),
		localSnapshotPath,
	}

	if b.Config.Kubernetes.Kubeconfig != "" {
		copyArgs = append([]string{"--kubeconfig", b.Config.Kubernetes.Kubeconfig}, copyArgs...)
	}

	if b.Config.Kubernetes.Context != "" {
		copyArgs = append([]string{"--context", b.Config.Kubernetes.Context}, copyArgs...)
	}

	copyCmd := exec.Command("kubectl", copyArgs...)
	if output, err := copyCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("failed to copy snapshot from pod: %v, output: %s", err, string(output))
	}

	data, err := os.ReadFile(localSnapshotPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read snapshot file: %v", err)
	}

	cleanupArgs := []string{
		"exec",
		b.Config.Kubernetes.PodName,
		"-n", b.Config.Kubernetes.Namespace,
		"--",
		"rm", "-f", tempSnapshotPath,
	}

	if b.Config.Kubernetes.Kubeconfig != "" {
		cleanupArgs = append([]string{"--kubeconfig", b.Config.Kubernetes.Kubeconfig}, cleanupArgs...)
	}

	if b.Config.Kubernetes.Context != "" {
		cleanupArgs = append([]string{"--context", b.Config.Kubernetes.Context}, cleanupArgs...)
	}

	cleanupCmd := exec.Command("kubectl", cleanupArgs...)
	if output, err := cleanupCmd.CombinedOutput(); err != nil {
		log.Printf("Warning: failed to cleanup temp file in pod: %v, output: %s", err, string(output))
	}

	log.Printf("Snapshot successfully downloaded: %d bytes", len(data))
	return data, nil
}

// UploadToS3 загружает файл в S3 хранилище
func (b *OpenBaoBackup) UploadToS3(data []byte, filename string) error {
	s3Config := &aws.Config{
		Endpoint:         aws.String(b.Config.S3.Endpoint),
		Region:           aws.String("us-east-1"),
		DisableSSL:       aws.Bool(!b.Config.S3.Secure),
		S3ForcePathStyle: aws.Bool(true),
		Credentials:      credentials.NewStaticCredentials(b.Config.S3.AccessKey, b.Config.S3.SecretKey, ""),
	}

	if !b.Config.S3.VerifySSL {
		s3Config.HTTPClient = &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		}
	}

	sess, err := session.NewSession(s3Config)
	if err != nil {
		return fmt.Errorf("failed to create S3 session: %v", err)
	}

	uploader := s3manager.NewUploader(sess)

	// Создаем временный файл для загрузки
	tempFile := filepath.Join(b.TempDir, filename)
	if err := os.WriteFile(tempFile, data, 0644); err != nil {
		return fmt.Errorf("failed to create temp file: %v", err)
	}
	defer os.Remove(tempFile)

	file, err := os.Open(tempFile)
	if err != nil {
		return fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	// Формируем путь в S3
	s3Path := filename
	if b.Config.S3.Folder != "" {
		s3Path = fmt.Sprintf("%s/%s", b.Config.S3.Folder, filename)
	}

	_, err = uploader.Upload(&s3manager.UploadInput{
		Bucket: aws.String(b.Config.S3.Bucket),
		Key:    aws.String(s3Path),
		Body:   file,
	})

	if err != nil {
		return fmt.Errorf("failed to upload file to S3: %v", err)
	}

	log.Printf("Successfully uploaded %s to S3", filename)
	return nil
}

// CleanupOldBackups удаляет старые бэкапы из S3
func (b *OpenBaoBackup) CleanupOldBackups() error {
	s3Config := &aws.Config{
		Endpoint:         aws.String(b.Config.S3.Endpoint),
		Region:           aws.String("us-east-1"),
		DisableSSL:       aws.Bool(!b.Config.S3.Secure),
		S3ForcePathStyle: aws.Bool(true),
		Credentials:      credentials.NewStaticCredentials(b.Config.S3.AccessKey, b.Config.S3.SecretKey, ""),
	}

	if !b.Config.S3.VerifySSL {
		s3Config.HTTPClient = &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		}
	}

	sess, err := session.NewSession(s3Config)
	if err != nil {
		return fmt.Errorf("failed to create S3 session: %v", err)
	}

	svc := s3.New(sess)

	// Формируем префикс для поиска
	prefix := b.Config.Backup.Prefix
	if b.Config.S3.Folder != "" {
		prefix = fmt.Sprintf("%s/%s", b.Config.S3.Folder, b.Config.Backup.Prefix)
	}

	// Получаем список файлов
	resp, err := svc.ListObjectsV2(&s3.ListObjectsV2Input{
		Bucket: aws.String(b.Config.S3.Bucket),
		Prefix: aws.String(prefix),
	})
	if err != nil {
		return fmt.Errorf("failed to list objects: %v", err)
	}


	// Определяем стратегию очистки
	mode := strings.ToLower(strings.TrimSpace(b.Config.Backup.Cleanup.Mode))
	dryRun := b.Config.Backup.Cleanup.DryRun

	// Если явно выключено
	if mode == "disabled" {
		log.Println("Cleanup disabled by configuration")
		return nil
	}

	// Backward compatibility: если режим не указан, используем retention_days как age
	var objectsToDelete []*s3.ObjectIdentifier

	switch mode {
	case "", "age":
		ageDays := b.Config.Backup.Cleanup.AgeDays
		if ageDays <= 0 {
			ageDays = b.Config.Backup.RetentionDays
		}
		if ageDays <= 0 {
			log.Println("Cleanup skipped: no retention policy defined")
			return nil
		}
		cutoffTime := time.Now().AddDate(0, 0, -ageDays)
		for _, object := range resp.Contents {
			if object.LastModified.Before(cutoffTime) {
				objectsToDelete = append(objectsToDelete, &s3.ObjectIdentifier{Key: object.Key})
				log.Printf("Marked for deletion by age(%dd): %s (modified: %s)", ageDays, *object.Key, object.LastModified.Format(time.RFC3339))
			}
		}
	case "count":
		keep := b.Config.Backup.Cleanup.KeepLast
		if keep <= 0 {
			log.Println("Cleanup skipped: keep_last must be > 0")
			return nil
		}
		// Отсортировать объекты по дате (новые сначала)
		objects := resp.Contents
		sort.Slice(objects, func(i, j int) bool {
			return objects[i].LastModified.After(*objects[j].LastModified)
		})
		if len(objects) > keep {
			for _, object := range objects[keep:] {
				objectsToDelete = append(objectsToDelete, &s3.ObjectIdentifier{Key: object.Key})
				log.Printf("Marked for deletion by count(keep=%d): %s (modified: %s)", keep, *object.Key, object.LastModified.Format(time.RFC3339))
			}
		}
	default:
		log.Printf("Unknown cleanup mode '%s'. Skipping cleanup.", mode)
		return nil
	}

	if len(objectsToDelete) == 0 {
		log.Println("No old backups to delete")
		return nil
	}

	if dryRun {
		log.Printf("Dry-run enabled: would delete %d objects", len(objectsToDelete))
		return nil
	}

	// Удаляем файлы по сформированному списку
	_, err = svc.DeleteObjects(&s3.DeleteObjectsInput{
		Bucket: aws.String(b.Config.S3.Bucket),
		Delete: &s3.Delete{
			Objects: objectsToDelete,
			Quiet:   aws.Bool(false),
		},
	})
	if err != nil {
		return fmt.Errorf("failed to delete objects: %v", err)
	}

	log.Printf("Deleted %d old backups", len(objectsToDelete))
	return nil
}

// WritePrometheusMetrics записывает метрики для Prometheus
func (b *OpenBaoBackup) WritePrometheusMetrics() error {
	if b.Config.Monitoring.NodeExporterTextfile == "" {
		return nil
	}

	metrics := fmt.Sprintf(`# HELP openbao_backup_status Backup status (0 = success, 1 = failure)
# TYPE openbao_backup_status gauge
openbao_backup_status{user="%s"} %d
# HELP openbao_backup_duration_seconds Backup duration in seconds
# TYPE openbao_backup_duration_seconds gauge
openbao_backup_duration_seconds{user="%s"} %.2f
# HELP openbao_backup_size_bytes Backup size in bytes
# TYPE openbao_backup_size_bytes gauge
openbao_backup_size_bytes{user="%s"} %d
`,
		b.CurrentUser,
		map[bool]int{true: 0, false: 1}[b.BackupStatus == "success"],
		b.CurrentUser,
		b.Duration.Seconds(),
		b.CurrentUser,
		b.BackupSize,
	)

	// Создаем временный файл
	tempFile := filepath.Join(b.TempDir, "openbao_backup.prom")
	if err := os.WriteFile(tempFile, []byte(metrics), 0644); err != nil {
		return fmt.Errorf("failed to write metrics file: %v", err)
	}

	// Копируем в директорию node-exporter
	if err := os.Rename(tempFile, b.Config.Monitoring.NodeExporterTextfile); err != nil {
		return fmt.Errorf("failed to move metrics file: %v", err)
	}

	log.Printf("Prometheus metrics written to %s", b.Config.Monitoring.NodeExporterTextfile)
	return nil
}

// SendTelegramNotification отправляет уведомление в Telegram
func (b *OpenBaoBackup) SendTelegramNotification(message string, level string) error {
	if b.TelegramBot == nil {
		return fmt.Errorf("telegram bot not initialized")
	}

	// Добавляем эмодзи в зависимости от уровня уведомления
	var emoji string
	switch level {
	case "success":
		emoji = "✅"
	case "warning":
		emoji = "⚠️"
	case "error":
		emoji = "❌"
	default:
		emoji = "ℹ️"
	}

	// Форматируем: первая строка жирная, остальное обычное, без строки User
	parts := strings.SplitN(message, "\n", 2)
	title := parts[0]
	rest := ""
	if len(parts) > 1 {
		rest = parts[1]
	}
	fullMessage := fmt.Sprintf("<b>%s %s</b>", emoji, title)
	if rest != "" {
		fullMessage += "\n" + rest
	}
	fullMessage += fmt.Sprintf("\n\nTime: %s\nDuration: %.2f seconds\nSize: %d bytes",
		time.Now().Format(time.RFC3339), b.Duration.Seconds(), b.BackupSize)

	msg := tgbotapi.NewMessage(b.Config.Telegram.ChatID, fullMessage)
	msg.ParseMode = "HTML"
	_, err := b.TelegramBot.Send(msg)
	if err != nil {
		return fmt.Errorf("failed to send telegram message: %v", err)
	}

	log.Printf("Telegram notification sent: %s", message)
	return nil
}

// Run выполняет полный процесс бэкапа
func (b *OpenBaoBackup) Run() error {
	defer func() {
		b.Duration = time.Since(b.StartTime)
	}()

	log.Println("Starting OpenBao backup process...")

	// Проверяем статус vault
	sealed, err := b.CheckVaultStatus()
	if err != nil {
		b.BackupStatus = "failure"
		return fmt.Errorf("failed to check vault status: %v", err)
	}

	if sealed {
		log.Println("Vault is sealed, attempting to unseal...")
		if err := b.UnsealVault(); err != nil {
			b.BackupStatus = "failure"
			return fmt.Errorf("failed to unseal vault: %v", err)
		}
		log.Println("Vault unsealed successfully")
	}

	// Создаем снапшот
	snapshotData, err := b.CreateSnapshot()
	if err != nil {
		b.BackupStatus = "failure"
		return fmt.Errorf("failed to create snapshot: %v", err)
	}

	// Формируем имя файла
	timestamp := time.Now().Format("2006-01-02_15-04-05")
	filename := fmt.Sprintf("%s_%s.bak", b.Config.Backup.Prefix, timestamp)
	b.BackupFilename = filename
	b.BackupSize = int64(len(snapshotData))

	// Загружаем в S3
	if err := b.UploadToS3(snapshotData, filename); err != nil {
		b.BackupStatus = "failure"
		return fmt.Errorf("failed to upload to S3: %v", err)
	}

	// Очищаем старые бэкапы
	if err := b.CleanupOldBackups(); err != nil {
		log.Printf("Warning: failed to cleanup old backups: %v", err)
	}

	// Записываем метрики
	if err := b.WritePrometheusMetrics(); err != nil {
		log.Printf("Warning: failed to write prometheus metrics: %v", err)
	}

	// Отправляем уведомление
	successMsg := fmt.Sprintf("OpenBao backup completed successfully\nFilename: %s", filename)
	if err := b.SendTelegramNotification(successMsg, "success"); err != nil {
		log.Printf("Warning: failed to send success notification: %v", err)
	}

	log.Println("Backup process completed successfully")
	b.BackupStatus = "success"
	return nil
}

// Close очищает ресурсы
func (b *OpenBaoBackup) Close() error {
	// Закрываем SSH соединение
	if b.SSHClient != nil {
		b.SSHClient.Close()
	}

	// Удаляем временную директорию
	if b.TempDir != "" {
		if err := os.RemoveAll(b.TempDir); err != nil {
			return fmt.Errorf("failed to cleanup temp dir: %v", err)
		}
	}
	return nil
}

// loadConfig загружает конфигурацию из YAML файла
func loadConfig(configPath string) (Config, error) {
	var config Config

	if configPath == "" {
		configPath = "config.yaml"
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return config, fmt.Errorf("failed to read config file: %v", err)
	}

	if err := yaml.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("failed to parse YAML config: %v", err)
	}

	// Валидация обязательных полей
	if config.OpenBao.URL == "" || config.OpenBao.Token == "" {
		return config, fmt.Errorf("missing required OpenBao configuration")
	}
	if config.S3.Endpoint == "" || config.S3.Bucket == "" || config.S3.AccessKey == "" || config.S3.SecretKey == "" {
		return config, fmt.Errorf("missing required S3 configuration")
	}
	if config.Telegram.BotToken == "" || config.Telegram.ChatID == 0 {
		return config, fmt.Errorf("missing required Telegram configuration")
	}

	// Устанавливаем значения по умолчанию для опциональных полей
	if config.Backup.DataDir == "" {
		config.Backup.DataDir = "/var/lib/openbao/data"
	}
	if config.Backup.ServiceName == "" {
		config.Backup.ServiceName = "openbao"
	}
	if config.Backup.BackupUser == "" {
		config.Backup.BackupUser = "openbao"
	}
	if config.Backup.TempDir == "" {
		config.Backup.TempDir = "/tmp"
	}
	if config.Backup.RetentionDays == 0 {
		config.Backup.RetentionDays = 7
	}
	// Значения по умолчанию для дней месяца, если не заданы
	if len(config.Backup.DaysOfMonth) == 0 {
		config.Backup.DaysOfMonth = []int{1, 10, 20}
	}
	// Фильтрация некорректных значений (оставляем 1..31 и убираем дубли)
	daySeen := map[int]bool{}
	var days []int
	for _, d := range config.Backup.DaysOfMonth {
		if d >= 1 && d <= 31 && !daySeen[d] {
			daySeen[d] = true
			days = append(days, d)
		}
	}
	config.Backup.DaysOfMonth = days
	if config.Kubernetes.Namespace == "" {
		config.Kubernetes.Namespace = "openbao"
	}
	if config.Kubernetes.PodName == "" {
		config.Kubernetes.PodName = "openbao-0"
	}
	if config.Kubernetes.ContainerName == "" {
		config.Kubernetes.ContainerName = "openbao"
	}
	if config.RemoteHost.Port == 0 {
		config.RemoteHost.Port = 22
	}

	return config, nil
}

// min возвращает минимальное из двух чисел
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func main() {
	// Настройка логгера
	log.SetOutput(os.Stdout)
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	logFile, err := os.OpenFile("openbao_backup.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Printf("Failed to open log file: %v", err)
	} else {
		defer logFile.Close()
		log.SetOutput(io.MultiWriter(os.Stdout, logFile))
	}

	configPath := "config.yaml"
	if len(os.Args) > 1 {
		configPath = os.Args[1]
	}

	// Загружаем конфиг для определения расписания
	config, err := loadConfig(configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Если заданы дни месяца, запускаем планировщик
	if len(config.Backup.DaysOfMonth) > 0 {
		log.Printf("Scheduler enabled. Days of month: %v", config.Backup.DaysOfMonth)
		lastRunDate := ""
		for {
			now := time.Now()
			currentDay := now.Day()
			currentDate := now.Format("2006-01-02")
			if containsInt(config.Backup.DaysOfMonth, currentDay) && lastRunDate != currentDate {
				// Выполняем бэкап
				b, err := NewOpenBaoBackup(configPath)
				if err != nil {
					log.Printf("Failed to create backup instance: %v", err)
				} else {
					func() {
						defer b.Close()
						var lastErr error
						for attempt := 1; attempt <= b.Config.Backup.Attempts; attempt++ {
							log.Printf("Backup attempt %d/%d", attempt, b.Config.Backup.Attempts)
							if err := b.Run(); err != nil {
								lastErr = err
								log.Printf("Backup attempt %d failed: %v", attempt, err)
								if attempt < b.Config.Backup.Attempts {
									waitTime := time.Duration(attempt * 30) * time.Second
									log.Printf("Waiting %v before next attempt", waitTime)
									time.Sleep(waitTime)
								}
								continue
							}
							lastErr = nil
							break
						}
						if lastErr != nil {
							log.Printf("All backup attempts failed: %v", lastErr)
							if notifyErr := b.SendTelegramNotification(fmt.Sprintf("Backup failed after %d attempts: %v", b.Config.Backup.Attempts, lastErr), "error"); notifyErr != nil {
								log.Printf("Failed to send error notification: %v", notifyErr)
							}
						} else {
							lastRunDate = currentDate
						}
					}()
				}
			}
			// Спим минуту между проверками
			time.Sleep(1 * time.Minute)
		}
	}

	// Если расписание не задано (теоретически), запускаем один раз как раньше
	b, err := NewOpenBaoBackup(configPath)
	if err != nil {
		log.Fatalf("Failed to create backup instance: %v", err)
	}
	defer b.Close()

	var lastErr error
	for attempt := 1; attempt <= b.Config.Backup.Attempts; attempt++ {
		log.Printf("Backup attempt %d/%d", attempt, b.Config.Backup.Attempts)
		if err := b.Run(); err != nil {
			lastErr = err
			log.Printf("Backup attempt %d failed: %v", attempt, err)
			if attempt < b.Config.Backup.Attempts {
				waitTime := time.Duration(attempt * 30) * time.Second
				log.Printf("Waiting %v before next attempt", waitTime)
				time.Sleep(waitTime)
			}
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		log.Printf("All backup attempts failed: %v", lastErr)
		if notifyErr := b.SendTelegramNotification(fmt.Sprintf("Backup failed after %d attempts: %v", b.Config.Backup.Attempts, lastErr), "error"); notifyErr != nil {
			log.Printf("Failed to send error notification: %v", notifyErr)
		}
		os.Exit(1)
	}
	os.Exit(0)
}

// containsInt проверяет наличие значения в срезе
func containsInt(items []int, target int) bool {
	for _, v := range items {
		if v == target {
			return true
		}
	}
	return false
}