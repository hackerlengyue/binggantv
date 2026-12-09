//
//  KSPictureInPictureController.swift
//  KSPlayer
//
//  Created by kintan on 2023/1/28.
//

import AVKit

@available(tvOS 14.0, *)
public class KSPictureInPictureController: AVPictureInPictureController {
    private static var pipController: KSPictureInPictureController?
    private var originalViewController: UIViewController?
    private var view: KSPlayerLayer?
    private weak var viewController: UIViewController?
    private weak var presentingViewController: UIViewController?
    private(set) var didDismissUserInterface = false
    private var hasStartedPictureInPicture = false
    /// Test hooks observing UI dismissal and restore decisions without requiring
    /// a UIKit navigation hierarchy on macOS.
    var popsViewControllerForTesting: Bool?
    var onDismissUserInterfaceForTesting: (() -> Void)?
    var onRestoreUserInterfaceForTesting: (() -> Void)?

    private var shouldPopViewController: Bool {
        popsViewControllerForTesting ?? KSOptions.isPipPopViewController
    }

    func stop(restoreUserInterface: Bool) {
        // A failed start also lands here through `isPipActive = false`; it must
        // not unmute or start playback the user never asked for.
        let wasActive = isPictureInPictureActive || hasStartedPictureInPicture
        let hadDismissedUI = didDismissUserInterface
        hasStartedPictureInPicture = false
        didDismissUserInterface = false
        stopPictureInPicture()
        delegate = nil
        if KSPictureInPictureController.pipController === self {
            KSPictureInPictureController.pipController = nil
        }
        // Capture what the restore needs before clearing the properties.
        // Clearing them synchronously after scheduling made an off-main
        // restore find nil and give up.
        let original = originalViewController
        let controller = viewController
        let presenter = presentingViewController
        let layer = view
        let restoreHook = onRestoreUserInterfaceForTesting
        originalViewController = nil
        viewController = nil
        presentingViewController = nil
        view = nil
        _ = (original, controller, presenter)
        guard shouldPopViewController else {
            return
        }
        if restoreUserInterface, wasActive || hadDismissedUI {
            restoreHook?()
            if wasActive {
                layer?.player.isMuted = false
                layer?.play()
            }
        }
    }

    func start(view: KSPlayerLayer) {
        // The delegate has to be in place before the PiP window appears: the
        // didStart/restore callbacks of this very start would otherwise be
        // dropped, leaving the layer's isPipActive out of sync with the system.
        delegate = view
        self.view = view
        hasStartedPictureInPicture = false
        didDismissUserInterface = false
        startPictureInPicture()
    }

    /// Invoked once AVKit confirms PiP has started via
    /// `pictureInPictureControllerDidStartPictureInPicture`. Deferring UI
    /// dismissal until active start ensures a failed start never leaves the
    /// player UI popped or dismissed.
    func didStartPictureInPicture() {
        guard let view else { return }
        hasStartedPictureInPicture = true
        guard shouldPopViewController else {
            return
        }
        guard !didDismissUserInterface else { return }
        didDismissUserInterface = true
        _ = KSPictureInPictureController.pipController
        KSPictureInPictureController.pipController = self
        onDismissUserInterfaceForTesting?()
    }

    static func mute() {
        pipController?.view?.player.isMuted = true
    }
}
