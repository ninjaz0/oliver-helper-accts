import OliverACCTSKit
import SwiftUI

// Shared, adaptive (light/dark) SwiftUI surfaces for the popover, settings and login windows.
// Only macOS 14 APIs; colors are semantic so both appearances stay native.

// MARK: - Tone

enum Tone: Equatable {
    case neutral
    case accent
    case success
    case warning
    case danger

    var color: Color {
        switch self {
        case .neutral: return Color.secondary
        case .accent: return Color.blue
        case .success: return Color.green
        case .warning: return Color.orange
        case .danger: return Color.red
        }
    }

    var fill: Color {
        switch self {
        case .neutral: return Color.primary.opacity(0.07)
        default: return color.opacity(0.14)
        }
    }

    var foreground: Color {
        self == .neutral ? Color.secondary : color
    }
}

enum StatusStyle {
    /// Connection tone for the header pill, mirroring the menu bar status logic.
    static func tone(for snap: LocalSnapshot) -> Tone {
        if !snap.enrolled { return .neutral }
        if MinimalDisplay.isReturnInFlight(for: snap) || MinimalDisplay.needsReturnRetry(for: snap)
            || snap.personalSwitch || snap.offlineWiped
            || snap.connectionState == "cert_expired" || snap.connectionState == "reconnecting" {
            return .warning
        }
        if snap.connectionState == "revoked" { return .danger }
        if snap.connectionState == "online" { return .success }
        return .neutral
    }
}

extension AccountSwitcherItem {
    var tagTone: Tone {
        if source == .personal { return .neutral }
        return isLease ? .success : .accent
    }
}

// MARK: - Pills & Tags

/// Tinted capsule with a leading dot, e.g. "● 在线".
struct StatusPill: View {
    let text: String
    let tone: Tone

    var body: some View {
        HStack(spacing: 5) {
            Circle()
                .fill(tone.color)
                .frame(width: 6, height: 6)
            Text(text)
                .font(.caption.weight(.medium))
                .lineLimit(1)
        }
        .foregroundStyle(tone.foreground)
        .padding(.horizontal, 8)
        .padding(.vertical, 3)
        .background(Capsule(style: .continuous).fill(tone.fill))
        .overlay(Capsule(style: .continuous).strokeBorder(tone.color.opacity(0.2), lineWidth: 0.5))
        .fixedSize()
    }
}

/// Compact capsule tag, e.g. "A 模式" / "B 模式" / "本机".
struct TagCapsule: View {
    let text: String
    let tone: Tone

    var body: some View {
        Text(text)
            .font(.caption2.weight(.semibold))
            .foregroundStyle(tone.foreground)
            .lineLimit(1)
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .background(Capsule(style: .continuous).fill(tone.fill))
            .fixedSize()
    }
}

// MARK: - Surfaces

/// Hairline-bordered rounded card that adapts to light and dark appearance.
struct CardBackground: ViewModifier {
    let cornerRadius: CGFloat
    @Environment(\.colorScheme) private var colorScheme

    init(cornerRadius: CGFloat = 10) {
        self.cornerRadius = cornerRadius
    }

    func body(content: Content) -> some View {
        content
            .background(
                RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                    .fill(colorScheme == .dark ? Color.white.opacity(0.05) : Color.white.opacity(0.72))
            )
            .overlay(
                RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                    .strokeBorder(Color.primary.opacity(colorScheme == .dark ? 0.12 : 0.08), lineWidth: 1)
            )
    }
}

extension View {
    func cardBackground(cornerRadius: CGFloat = 10) -> some View {
        modifier(CardBackground(cornerRadius: cornerRadius))
    }
}

/// System Settings style inset group: muted title above a card, optional trailing accessory.
struct SectionCard<Accessory: View, Content: View>: View {
    let title: String
    let accessory: Accessory
    let content: Content

    init(_ title: String, @ViewBuilder accessory: () -> Accessory, @ViewBuilder content: () -> Content) {
        self.title = title
        self.accessory = accessory()
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .center, spacing: 8) {
                Text(title)
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(.secondary)
                Spacer(minLength: 8)
                accessory
            }
            .padding(.horizontal, 4)
            .frame(minHeight: 22)

            VStack(alignment: .leading, spacing: 0) {
                content
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .cardBackground()
        }
    }
}

extension SectionCard where Accessory == EmptyView {
    init(_ title: String, @ViewBuilder content: () -> Content) {
        self.init(title, accessory: { EmptyView() }, content: content)
    }
}

/// Inset hairline divider between rows inside a card.
struct CardDivider: View {
    var leading: CGFloat = 12

    var body: some View {
        Divider()
            .padding(.leading, leading)
    }
}

/// Row container with a real hover state and optional selected (accent) highlight.
struct HoverRow<Content: View>: View {
    let isSelected: Bool
    let content: Content
    private var isHovered = State(initialValue: false)
    @Environment(\.isEnabled) private var isEnabled

    init(isSelected: Bool = false, @ViewBuilder content: () -> Content) {
        self.isSelected = isSelected
        self.content = content()
    }

    var body: some View {
        content
            .padding(.horizontal, 10)
            .padding(.vertical, 7)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .fill(rowFill)
            )
            .overlay(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .strokeBorder(isSelected ? Color.accentColor.opacity(0.28) : Color.clear, lineWidth: 1)
            )
            .contentShape(Rectangle())
            .onHover { hovering in
                isHovered.wrappedValue = hovering
            }
            .animation(.easeOut(duration: 0.12), value: isHovered.wrappedValue)
    }

    private var rowFill: Color {
        if isSelected { return Color.accentColor.opacity(0.10) }
        if isHovered.wrappedValue && isEnabled { return Color.primary.opacity(0.05) }
        return Color.clear
    }
}

// MARK: - Banners

/// Tinted rounded banner with a leading SF Symbol and optional trailing accessory.
struct NoticeBanner<Accessory: View>: View {
    let symbol: String
    let text: String
    let tone: Tone
    let accessory: Accessory

    init(symbol: String, text: String, tone: Tone, @ViewBuilder accessory: () -> Accessory) {
        self.symbol = symbol
        self.text = text
        self.tone = tone
        self.accessory = accessory()
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: symbol)
                .font(.caption.weight(.semibold))
                .foregroundStyle(tone.foreground)
                .frame(width: 14)
            Text(text)
                .font(.caption)
                .foregroundStyle(.primary)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: .infinity, alignment: .leading)
            accessory
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 8)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .fill(tone == .neutral ? Color.primary.opacity(0.05) : tone.color.opacity(0.10))
        )
        .overlay(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .strokeBorder(tone == .neutral ? Color.primary.opacity(0.08) : tone.color.opacity(0.22), lineWidth: 0.5)
        )
    }
}

extension NoticeBanner where Accessory == EmptyView {
    init(symbol: String, text: String, tone: Tone) {
        self.init(symbol: symbol, text: text, tone: tone, accessory: { EmptyView() })
    }
}

// MARK: - Icons

/// Rounded tile holding an SF Symbol (app glyph, row icons).
struct SymbolTile: View {
    let symbol: String
    var size: CGFloat = 22
    var tone: Tone = .neutral

    var body: some View {
        Image(systemName: symbol)
            .font(.system(size: size * 0.5, weight: .semibold))
            .foregroundStyle(tone.foreground)
            .frame(width: size, height: size)
            .background(
                RoundedRectangle(cornerRadius: size * 0.27, style: .continuous)
                    .fill(tone.fill)
            )
    }
}

// MARK: - Buttons

/// Prominent (filled accent) or regular bordered style, chosen at runtime.
struct ActionButtonStyle: ViewModifier {
    let prominent: Bool

    @ViewBuilder
    func body(content: Content) -> some View {
        if prominent {
            content.buttonStyle(.borderedProminent)
        } else {
            content.buttonStyle(.bordered)
        }
    }
}

/// Low-emphasis text/icon button with a hover background (footers, links).
struct SubtleButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        SubtleButtonBody(configuration: configuration)
    }

    private struct SubtleButtonBody: View {
        let configuration: ButtonStyleConfiguration
        private var isHovered = State(initialValue: false)
        @Environment(\.isEnabled) private var isEnabled

        init(configuration: ButtonStyleConfiguration) {
            self.configuration = configuration
        }

        var body: some View {
            configuration.label
                .font(.caption)
                .labelStyle(.titleAndIcon)
                .foregroundStyle(isHovered.wrappedValue && isEnabled ? Color.primary : Color.secondary)
                .padding(.horizontal, 7)
                .padding(.vertical, 4)
                .background(
                    RoundedRectangle(cornerRadius: 6, style: .continuous)
                        .fill(isHovered.wrappedValue && isEnabled ? Color.primary.opacity(0.07) : Color.clear)
                )
                .opacity(isEnabled ? (configuration.isPressed ? 0.6 : 1) : 0.45)
                .contentShape(Rectangle())
                .onHover { hovering in
                    isHovered.wrappedValue = hovering
                }
                .animation(.easeOut(duration: 0.12), value: isHovered.wrappedValue)
        }
    }
}

// MARK: - Tab bar

extension SettingsUIState.Tab {
    var symbol: String {
        switch self {
        case .current: return "person.crop.circle"
        case .environment: return "shippingbox"
        case .settings: return "gearshape"
        }
    }
}

/// Pill-style segmented tab bar with a sliding selection indicator.
struct PillTabBar: View {
    @Binding var selection: SettingsUIState.Tab
    @Namespace private var indicator
    @Environment(\.colorScheme) private var colorScheme

    init(selection: Binding<SettingsUIState.Tab>) {
        self._selection = selection
    }

    var body: some View {
        HStack(spacing: 2) {
            ForEach(SettingsUIState.Tab.allCases) { tab in
                let selected = tab == selection
                Button {
                    withAnimation(.easeInOut(duration: 0.18)) {
                        selection = tab
                    }
                } label: {
                    Label(tab.rawValue, systemImage: tab.symbol)
                        .labelStyle(.titleAndIcon)
                        .font(.callout.weight(selected ? .semibold : .regular))
                        .foregroundStyle(selected ? Color.primary : Color.secondary)
                        .padding(.horizontal, 12)
                        .padding(.vertical, 4)
                        .background {
                            if selected {
                                Capsule(style: .continuous)
                                    .fill(colorScheme == .dark ? Color.white.opacity(0.14) : Color.white)
                                    .shadow(color: Color.black.opacity(0.08), radius: 1, x: 0, y: 1)
                                    .matchedGeometryEffect(id: "pill", in: indicator)
                            }
                        }
                        .contentShape(Capsule())
                }
                .buttonStyle(.plain)
                .accessibilityAddTraits(selected ? .isSelected : [])
            }
        }
        .padding(3)
        .background(Capsule(style: .continuous).fill(Color.primary.opacity(0.06)))
    }
}
