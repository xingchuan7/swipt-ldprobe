import Foundation
import LibSwipt
import Perception

@Perceptible
final class LockdownPairingSession {
    enum State: Equatable {
        case idle
        case connecting
        case waitingForTrust
        case failed(String)
    }

    private(set) var state: State = .idle

    let hostName: String = {
        let info = Bundle.main.localizedInfoDictionary ?? Bundle.main.infoDictionary
        return info?["CFBundleDisplayName"] as? String ?? "Swipt"
    }()

    @PerceptionIgnored private let device: LibSwiptDevice
    @PerceptionIgnored private var session: LibSwiptLockdownPairingSession?

    init(device: LibSwiptDevice) {
        self.device = device
    }

    var isInProgress: Bool {
        switch state {
        case .connecting, .waitingForTrust: true
        default: false
        }
    }

    func start() {
        guard session == nil else { return }
        do {
            try PairingStore.shared.ensureBackupBeforeOverwrite()
        } catch {
            state = .failed(error.localizedDescription)
            return
        }

        let events = LockdownPairingEvents { [weak self] event in
            DispatchQueue.main.async { self?.handle(event) }
        }
        guard let newSession = device.newLockdownPairingSession(hostName, handler: events) else {
            state = .failed(String(localized: "Couldn’t start the lockdown pairing session."))
            return
        }
        session = newSession
        state = .connecting
        newSession.start()
    }

    func cancel() {
        guard session != nil else { return }
        finish()
        state = .idle
    }

    func acknowledgeFailure() {
        if case .failed = state {
            state = .idle
        }
    }

    private func handle(_ event: LockdownPairingEvent) {
        guard session != nil else { return }
        switch event {
        case .waitingForTrust:
            state = .waitingForTrust
        case .paired(let record):
            do {
                try PairingStore.shared.save(record)
            } catch {
                finish()
                state = .failed(error.localizedDescription)
                return
            }
            finish()
            state = .idle
        case .failed(let message):
            finish()
            state = .failed(message)
        }
    }

    private func finish() {
        if let session {
            let box = UncheckedSendable(value: session)
            DispatchQueue.global(qos: .userInitiated).async { box.value.close() }
        }
        session = nil
    }
}
