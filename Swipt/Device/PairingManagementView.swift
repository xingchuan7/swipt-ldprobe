import Perception
import SwiftUI
#if os(iOS)
import UIKit
#endif
import UniformTypeIdentifiers

struct PairingManagementView: View {
    @State private var isPickingFile = false
    @State private var showLockdownConfirm = false
    @State private var showRestoreConfirm = false
    @State private var alert: AlertState?

    private let pairing = PairingStore.shared
    private let lockdownSession = Platform.shared.device.lockdownPairingSession

    var body: some View {
        WithPerceptionTracking {
            Form {
                Section("Current Pairing") {
                    LabeledContentCompat("Type") {
                        Text(currentPairingType)
                    }
                    if let name = pairing.device?.name, !name.isEmpty {
                        LabeledContentCompat("Device") {
                            Text(verbatim: name)
                        }
                    }
                    if let udid = pairing.device?.udid, !udid.isEmpty {
                        LabeledContentCompat("UDID") {
                            Text(verbatim: udid)
                                .font(.caption.monospaced())
                                .lineLimit(1)
                                .truncationMode(.middle)
                        }
                    }
                }

                Section {
                    LabeledContentCompat("Backup Status") {
                        Text(backupStatusText)
                    }
                    Button {
                        createBackupNow()
                    } label: {
                        Label("Back Up Current Pairing Record", systemImage: "externaldrive.badge.plus")
                    }
                    .formRowButtonStyleCompat()
                    .disabled(lockdownSession.isInProgress)

                    Button {
                        exportBackup()
                    } label: {
                        Label("Export Backed-Up Pairing Record…", systemImage: "square.and.arrow.up")
                    }
                    .formRowButtonStyleCompat()
                    .disabled(!pairing.canExportBackup || lockdownSession.isInProgress)

                    Button {
                        showRestoreConfirm = true
                    } label: {
                        Label("Restore Backed-Up Pairing Record", systemImage: "arrow.uturn.backward.circle")
                    }
                    .formRowButtonStyleCompat()
                    .disabled(!pairing.hasBackup || lockdownSession.isInProgress)
                } header: {
                    Text("Backup & Restore")
                } footer: {
                    Text("Swipt always backs up and verifies your current pairing record before writing a new one. If backup fails, the existing record is left untouched. Once a backup exists, it is never replaced, so the original pairing record stays recoverable. Use “Export Backed-Up Pairing Record…” to save the backup to Files or share it outside Swipt.")
                }

                Section {
                    if lockdownSession.isInProgress {
                        HStack(spacing: 12) {
                            ProgressView()
                            Text(lockdownProgressText)
                        }
                        Button(role: .destructive) {
                            lockdownSession.cancel()
                        } label: {
                            Label("Cancel Lockdown Pairing", systemImage: "xmark.circle")
                        }
                        .formRowButtonStyleCompat()
                    } else {
                        Button {
                            showLockdownConfirm = true
                        } label: {
                            Label("Create Lockdown Pairing on This Device", systemImage: "lock.shield")
                        }
                        .formRowButtonStyleCompat()
                    }
                } header: {
                    Text("Classic Lockdown (Experimental)")
                } footer: {
                    Text("Experimental and unverified on iOS 27.3. Requires Wi-Fi. When the system prompt “Trust This Computer?” appears, tap “Trust” and enter your device passcode if asked.")
                }

                Section("Other Pairing Options") {
                    Button {
                        isPickingFile = true
                    } label: {
                        Label("Import Pairing File…", systemImage: "doc.badge.plus")
                    }
                    .formRowButtonStyleCompat()
                    .disabled(lockdownSession.isInProgress)

                    NavigationLink {
                        PairingSetupView()
                    } label: {
                        Label("Pair in Settings", systemImage: "link")
                    }
                    .disabled(lockdownSession.isInProgress)
                }
            }
            .navigationBarTitleDisplayMode(.inline)
            .navigationTitle("Device Pairing")
            .fileImporter(isPresented: $isPickingFile, allowedContentTypes: [.item]) { result in
                if case .success(let url) = result {
                    importFile(url)
                }
            }
            .confirmationDialog(
                "Create Lockdown Pairing on This Device?",
                isPresented: $showLockdownConfirm,
                titleVisibility: .visible
            ) {
                Button("Start Pairing") {
                    lockdownSession.start()
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("Swipt will first back up and verify your current pairing record. When the system prompt “Trust This Computer?” appears, tap “Trust” and enter your device passcode if asked.")
            }
            .confirmationDialog(
                "Restore Backed-Up Pairing Record?",
                isPresented: $showRestoreConfirm,
                titleVisibility: .visible
            ) {
                Button("Restore") {
                    restoreBackupNow()
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("This replaces the active pairing record with your verified backup.")
            }
            .alert(problemAlert)
        }
    }

    private var currentPairingType: String {
        guard let device = pairing.device else {
            return String(localized: "Not Paired")
        }
        return device.isLockdown
            ? String(localized: "Classic Lockdown")
            : String(localized: "Remote Pairing")
    }

    private var backupStatusText: String {
        guard let meta = pairing.backupMeta else {
            return String(localized: "No Backup")
        }
        if !meta.hadExistingRecord {
            return String(localized: "Verified (No Prior Record)")
        }
        let kind: String
        switch meta.recordKind {
        case "lockdown": kind = String(localized: "Classic Lockdown")
        case "remote": kind = String(localized: "Remote Pairing")
        default: kind = meta.recordKind
        }
        return String(localized: "Verified ((kind), (meta.byteCount) B)")
    }

    private var lockdownProgressText: String {
        switch lockdownSession.state {
        case .connecting:
            return String(localized: "Connecting to lockdownd…")
        case .waitingForTrust:
            return String(localized: "Waiting for Trust — tap “Trust” and enter your passcode if asked…")
        case .idle, .failed:
            return ""
        }
    }

    private var problemAlert: Binding<AlertState?> {
        Binding {
            if let alert {
                return alert
            }
            if case .failed(let message) = lockdownSession.state {
                return AlertState(String(localized: "Couldn’t Create Lockdown Pairing"), errorMessage: message)
            }
            return nil
        } set: { state in
            guard state == nil else { return }
            alert = nil
            lockdownSession.acknowledgeFailure()
        }
    }

    private func createBackupNow() {
        let existed = pairing.hasBackup
        do {
            _ = try pairing.createBackup()
            if existed {
                alert = AlertState(
                    title: String(localized: "Existing Backup Kept"),
                    message: String(localized: "A verified backup already exists. It was not replaced, so the original pairing record stays recoverable.")
                )
            } else {
                alert = AlertState(
                    title: String(localized: "Backup Verified"),
                    message: String(localized: "Your current pairing record has been backed up and byte-verified.")
                )
            }
        } catch {
            alert = AlertState(String(localized: "Couldn’t Back Up Pairing Record"), error: error)
        }
    }

    private func restoreBackupNow() {
        do {
            try pairing.restoreBackup()
            alert = AlertState(
                title: String(localized: "Backup Restored"),
                message: String(localized: "Your backed-up pairing record has been restored.")
            )
        } catch {
            alert = AlertState(String(localized: "Couldn’t Restore Pairing Record"), error: error)
        }
    }

    private func exportBackup() {
        do {
            let file = try pairing.exportBackupFile()
            #if os(iOS)
            guard let top = topViewController() else { return }
            let controller = UIActivityViewController(activityItems: [file], applicationActivities: nil)
            if let popover = controller.popoverPresentationController {
                popover.sourceView = top.view
                popover.sourceRect = CGRect(origin: CGPoint(x: top.view.bounds.midX, y: top.view.bounds.midY), size: .zero)
                popover.permittedArrowDirections = []
            }
            top.present(controller, animated: true)
            #endif
        } catch {
            alert = AlertState(String(localized: "Couldn’t Export Pairing Backup"), error: error)
        }
    }

    private func importFile(_ url: URL) {
        Task {
            do {
                try pairing.save(try await url.pickedFileContents())
            } catch {
                alert = AlertState(String(localized: "Couldn’t Import the Pairing File"), error: error)
            }
        }
    }
}
