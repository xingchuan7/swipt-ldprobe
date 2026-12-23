import Perception
import SwiftUI
import UIKit
import UniformTypeIdentifiers

struct PairingSetupView: View {
    var next: (() -> Void)? = nil

    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @State private var isPickingFile = false
    @State private var showLockdownConfirm = false
    @State private var alert: AlertState?

    private let pairing = PairingStore.shared
    private let session = Platform.shared.device.pairingSession
    private let lockdownSession = Platform.shared.device.lockdownPairingSession

    var body: some View {
        WithPerceptionTracking {
            SetupPage(
                "link", Text("Pair with This Device"),
                description: description
            ) {
                if #available(iOS 27, *) {
                    PairingGuideView(hostName: session.hostName)
                    VStack(alignment: .leading, spacing: 10) {
                        SetupStepLine(number: 1, text: Text("Go to Settings › Privacy & Security › Developer Mode."))
                        SetupStepLine(number: 2, text: Text("Tap “\("Pair with \(session.hostName)")”."))
                        SetupStepLine(number: 3, text: Text("Enter the pairing code shown in the Live Activity."))
                    }
                    switch session.state {
                    case .code(let pin):
                        PairingCodeView(pin: pin)
                    case .waiting:
                        InlineProgress("Waiting for Settings")
                    case .idle, .failed:
                        EmptyView()
                    }
                }
            } actions: {
                if lockdownSession.isInProgress {
                    InlineProgress(verbatim:
                        lockdownSession.state == .waitingForTrust
                            ? String(localized: "Waiting for Trust — tap “Trust” and enter your passcode if asked…")
                            : String(localized: "Connecting to lockdownd…")
                    )
                    SetupSecondaryButton(title: Text("Cancel")) { lockdownSession.cancel() }
                } else if #available(iOS 27, *) {
                    SetupPrimaryButton(title: Text("Pair in Settings"), action: pairInSettings)
                    if session.isInProgress {
                        SetupSecondaryButton(title: Text("Cancel")) { session.cancel() }
                    } else {
                        SetupSecondaryButton(title: Text("Import Pairing File…")) { isPickingFile = true }
                        SetupSecondaryButton(title: Text("Create Lockdown Pairing on This Device")) { showLockdownConfirm = true }
                        if pairing.hasBackup {
                            SetupSecondaryButton(title: Text("Restore Backed-Up Pairing Record"), action: restoreBackup)
                        }
                    }
                } else {
                    SetupPrimaryButton(title: Text("Import Pairing File…")) { isPickingFile = true }
                    SetupSecondaryButton(title: Text("Create Lockdown Pairing on This Device")) { showLockdownConfirm = true }
                    if pairing.hasBackup {
                        SetupSecondaryButton(title: Text("Restore Backed-Up Pairing Record"), action: restoreBackup)
                    }
                    SetupSecondaryButton(title: Text("How to Get This File")) {
                        openURL(URL(string: "https://swipt.io/\(Bundle.main.preferredLocalizations.first ?? "en")/docs/setup")!)
                    }
                }
            }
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
            .alert(problemAlert)
            .onChangeCompat(of: pairing.revision) {
                guard pairing.isPaired else { return }
                if let next {
                    next()
                } else {
                    dismiss()
                }
            }
        }
    }

    private var description: Text {
        let description = String(localized: "Swipt needs to pair with this device to connect to its developer services.")
        if #available(iOS 27, *) {
            return Text(verbatim: description)
        }
        return Text(verbatim: description + "\n\n" + String(localized: "On devices running a version earlier than iOS 27, Swipt can’t provide self-service pairing, so you need a computer to get a pairing file."))
    }

    private var problemAlert: Binding<AlertState?> {
        Binding {
            if let alert {
                return alert
            }
            if case .failed(let problem) = session.state {
                return AlertState(problem.title, errorMessage: problem.message)
            }
            if case .failed(let message) = lockdownSession.state {
                return AlertState(String(localized: "Couldn’t Create Lockdown Pairing"), errorMessage: message)
            }
            return nil
        } set: { state in
            guard state == nil else { return }
            alert = nil
            session.acknowledgeFailure()
            lockdownSession.acknowledgeFailure()
        }
    }

    private func pairInSettings() {
        session.start()
        guard session.isInProgress else { return }
        Task {
            if let url = URL(string: "App-Prefs:"), await UIApplication.shared.open(url) { return }
            if let url = URL(string: UIApplication.openSettingsURLString) {
                _ = await UIApplication.shared.open(url)
            }
        }
    }

    private func restoreBackup() {
        do {
            try pairing.restoreBackup()
        } catch {
            alert = AlertState(String(localized: "Couldn’t Restore Pairing Record"), error: error)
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

private struct PairingCodeView: View {
    let pin: String

    var body: some View {
        Text(verbatim: PairingSession.grouped(pin))
            .font(.system(size: 48, weight: .semibold, design: .monospaced))
            .minimumScaleFactor(0.5)
            .lineLimit(1)
            .textSelection(.enabled)
            .accessibilityLabel(Text(verbatim: pin.map(String.init).joined(separator: " ")))
            .padding(.vertical, 8)
    }
}
