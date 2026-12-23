import CryptoKit
import Foundation
import LibSwipt
import Perception
import os

struct PairedDevice {
    var name: String
    var canMatchService: Bool
    var isLockdown: Bool
    var udid: String
}

struct PairingBackupMeta: Codable, Equatable {
    var hadExistingRecord: Bool
    var createdAt: Date
    var byteCount: Int
    var sha256: String
    var recordKind: String
    var deviceName: String
}

@Perceptible
final class PairingStore {
    static let shared = PairingStore()

    private(set) var record: Data?
    private(set) var device: PairedDevice?
    private(set) var backupMeta: PairingBackupMeta?
    private(set) var revision = 0

    var isPaired: Bool { record != nil }
    var hasBackup: Bool { backupMeta != nil }
    var canExportBackup: Bool { backupMeta?.hadExistingRecord == true }

    init() {
        backupMeta = Self.loadBackupMeta()
        let record: Data
        do {
            record = try Data(contentsOf: AppDirectory.pairingRecord)
        } catch CocoaError.fileReadNoSuchFile {
            return
        } catch {
            ErrorAlert.shared.report(String(localized: "Couldn’t Read the Pairing Record"), error: error)
            return
        }
        do {
            device = try Self.check(record)
            self.record = record
        } catch {
            AppDirectory.logger.error("remove unreadable pairing record: \(error, privacy: .public)")
            // Never delete the original bytes until a verified copy of them exists.
            do {
                try preserveBeforeRemoval(record, preferred: AppDirectory.pairingRecordUnreadable)
                try FileManager.default.removeItem(at: AppDirectory.pairingRecord)
            } catch {
                AppDirectory.logger.error("keep unreadable pairing record because it could not be preserved: \(error, privacy: .public)")
            }
        }
    }

    private static func check(_ record: Data) throws -> PairedDevice {
        LibSwiptLog.installed
        var error: NSError?
        guard let info = LibSwiptParsePairingRecord(record, &error) else {
            throw error ?? MessageError("libswipt returned no pairing record information")
        }
        return PairedDevice(
            name: info.deviceName,
            canMatchService: info.canMatchService,
            isLockdown: info.isLockdown,
            udid: info.udid
        )
    }

    private static func sha256Hex(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private static func loadBackupMeta() -> PairingBackupMeta? {
        guard let data = try? Data(contentsOf: AppDirectory.pairingRecordBackupMeta) else { return nil }
        return try? JSONDecoder().decode(PairingBackupMeta.self, from: data)
    }

    private static func writeExcluded(_ data: Data, to url: URL) throws {
        try FileManager.default.createDirectory(at: AppDirectory.support, withIntermediateDirectories: true)
        var target = url
        try data.write(to: target, options: .atomic)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try target.setResourceValues(values)
    }

    private static func backupArtifactsExist() -> Bool {
        let fm = FileManager.default
        return fm.fileExists(atPath: AppDirectory.pairingRecordBackup.path)
            || fm.fileExists(atPath: AppDirectory.pairingRecordBackupMeta.path)
    }

    /// Creates the backup of the active pairing record only if no backup exists yet.
    /// An existing backup (the original record) is never replaced.
    @discardableResult
    func createBackup() throws -> PairingBackupMeta {
        if Self.backupArtifactsExist() {
            return try verifyBackup()
        }
        try FileManager.default.createDirectory(at: AppDirectory.support, withIntermediateDirectories: true)
        let meta: PairingBackupMeta
        if FileManager.default.fileExists(atPath: AppDirectory.pairingRecord.path) {
            let original = try Data(contentsOf: AppDirectory.pairingRecord)
            meta = try Self.writeBackup(original)
        } else {
            meta = PairingBackupMeta(
                hadExistingRecord: false,
                createdAt: Date(),
                byteCount: 0,
                sha256: "",
                recordKind: "none",
                deviceName: ""
            )
        }
        try Self.writeMeta(meta)
        backupMeta = meta
        return meta
    }

    /// Writes `original` to the backup file and verifies it byte for byte. Only called when no backup exists.
    private static func writeBackup(_ original: Data) throws -> PairingBackupMeta {
        try writeExcluded(original, to: AppDirectory.pairingRecordBackup)
        let verified = try Data(contentsOf: AppDirectory.pairingRecordBackup)
        guard verified == original else {
            throw MessageError(String(localized: "Backup verification failed: the copied bytes did not match the original pairing record."))
        }
        let parsed = try? check(original)
        let kind = parsed.map { $0.isLockdown ? "lockdown" : "remote" } ?? "unknown"
        return PairingBackupMeta(
            hadExistingRecord: true,
            createdAt: Date(),
            byteCount: original.count,
            sha256: sha256Hex(original),
            recordKind: kind,
            deviceName: parsed?.name ?? ""
        )
    }

    private static func writeMeta(_ meta: PairingBackupMeta) throws {
        let encoded = try JSONEncoder().encode(meta)
        try writeExcluded(encoded, to: AppDirectory.pairingRecordBackupMeta)
        let readBack = try Data(contentsOf: AppDirectory.pairingRecordBackupMeta)
        let decoded = try JSONDecoder().decode(PairingBackupMeta.self, from: readBack)
        guard decoded == meta else {
            throw MessageError(String(localized: "Backup metadata verification failed."))
        }
    }

    /// Preserves `bytes` before the active record is removed. Uses the backup slot when no backup exists,
    /// otherwise a separate file so the existing backup is never replaced.
    private func preserveBeforeRemoval(_ bytes: Data, preferred: URL) throws {
        if !Self.backupArtifactsExist() {
            let meta = try Self.writeBackup(bytes)
            try Self.writeMeta(meta)
            backupMeta = meta
            _ = try verifyBackup()
            return
        }
        if (try? verifyBackup()) != nil, backupMeta?.hadExistingRecord == true,
            let existing = try? Data(contentsOf: AppDirectory.pairingRecordBackup), existing == bytes {
            return
        }
        var target = preferred
        if FileManager.default.fileExists(atPath: target.path) {
            let existing = try Data(contentsOf: target)
            if existing == bytes { return }
            let name = target.deletingPathExtension().lastPathComponent
            target = AppDirectory.support.appendingPathComponent("\(name)-\(Self.sha256Hex(bytes).prefix(12)).plist")
            if let existing = try? Data(contentsOf: target), existing == bytes { return }
        }
        try Self.writeExcluded(bytes, to: target)
        let verified = try Data(contentsOf: target)
        guard verified == bytes else {
            throw MessageError(String(localized: "Backup verification failed: the copied bytes did not match the original pairing record."))
        }
    }

    @discardableResult
    func verifyBackup() throws -> PairingBackupMeta {
        let metaData = try Data(contentsOf: AppDirectory.pairingRecordBackupMeta)
        let meta = try JSONDecoder().decode(PairingBackupMeta.self, from: metaData)
        if meta.hadExistingRecord {
            let backupData = try Data(contentsOf: AppDirectory.pairingRecordBackup)
            guard backupData.count == meta.byteCount, Self.sha256Hex(backupData) == meta.sha256 else {
                throw MessageError(String(localized: "Existing pairing backup failed integrity verification."))
            }
        }
        backupMeta = meta
        return meta
    }

    /// Guarantees a verified backup exists before the active record is overwritten or deleted.
    func ensureBackupBeforeOverwrite() throws {
        if Self.backupArtifactsExist() {
            _ = try verifyBackup()
        } else {
            _ = try createBackup()
            _ = try verifyBackup()
        }
    }

    /// Copies the verified backup into a temporary folder for the share sheet / Files export.
    func exportBackupFile() throws -> URL {
        let meta = try verifyBackup()
        guard meta.hadExistingRecord else {
            throw MessageError(String(localized: "The backup records that there was no pairing record, so there is no file to export."))
        }
        let backupData = try Data(contentsOf: AppDirectory.pairingRecordBackup)
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("PairingBackupExport-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let file = directory.appendingPathComponent("Swipt-PairingRecord-backup.plist")
        try backupData.write(to: file, options: .atomic)
        guard try Data(contentsOf: file) == backupData else {
            throw MessageError(String(localized: "Backup verification failed: the copied bytes did not match the original pairing record."))
        }
        return file
    }

    func restoreBackup() throws {
        let meta = try verifyBackup()
        if meta.hadExistingRecord {
            let backupData = try Data(contentsOf: AppDirectory.pairingRecordBackup)
            let restoredDevice = try Self.check(backupData)
            try Self.writeExcluded(backupData, to: AppDirectory.pairingRecord)
            let verified = try Data(contentsOf: AppDirectory.pairingRecord)
            guard verified == backupData else {
                throw MessageError(String(localized: "Restore verification failed: restored bytes did not match the backup."))
            }
            record = backupData
            device = restoredDevice
            revision += 1
        } else {
            // Restoring "no record" removes the active record; preserve it first.
            if FileManager.default.fileExists(atPath: AppDirectory.pairingRecord.path) {
                try preserveBeforeRemoval(try Data(contentsOf: AppDirectory.pairingRecord), preferred: AppDirectory.pairingRecordCleared)
            }
            try? FileManager.default.removeItem(at: AppDirectory.pairingRecord)
            record = nil
            device = nil
            revision += 1
        }
    }

    func clear() {
        // Keep the active record if it cannot be preserved first.
        if FileManager.default.fileExists(atPath: AppDirectory.pairingRecord.path) {
            do {
                let current = try Data(contentsOf: AppDirectory.pairingRecord)
                if Self.backupArtifactsExist() {
                    // An existing backup is never replaced; keep a copy of the record being deleted as well.
                    try preserveBeforeRemoval(current, preferred: AppDirectory.pairingRecordCleared)
                } else {
                    try ensureBackupBeforeOverwrite()
                }
            } catch {
                AppDirectory.logger.error("pairing record not cleared because it could not be backed up: \(error, privacy: .public)")
                ErrorAlert.shared.report(String(localized: "Couldn’t Clear the Pairing Record"), error: error)
                return
            }
        }
        try? FileManager.default.removeItem(at: AppDirectory.pairingRecord)
        record = nil
        device = nil
        revision += 1
    }

    func save(_ record: Data) throws {
        try ensureBackupBeforeOverwrite()
        let device = try Self.check(record)
        try Self.writeExcluded(record, to: AppDirectory.pairingRecord)
        self.record = record
        self.device = device
        revision += 1
    }
}
