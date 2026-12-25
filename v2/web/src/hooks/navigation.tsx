import { link, route, type Page } from "@/lib/routes";
import { createContext, useContext, useEffect, useState, type ReactNode } from "react";

interface Navigation {
    page: Page;
    filter: string;
    navigate: (to: Page, filter?: string) => void;
    setFilter: (filter: string) => void;
}

const NavigationContext = createContext<Navigation | null>(null);

function currentRoute() {
    return route(new URL(window.location.href));
}

export function NavigationProvider({ children }: { children: ReactNode }) {
    const [location, setLocation] = useState(currentRoute);

    useEffect(() => {
        if (["/", "/dashbaord", "/dashbaord/"].includes(window.location.pathname)) {
            const { page, filter } = currentRoute();
            history.replaceState(null, "", link(page, filter));
        }
        function onPopState() {
            setLocation(currentRoute());
        }

        window.addEventListener("popstate", onPopState);
        return () => window.removeEventListener("popstate", onPopState);
    }, []);

    function navigate(page: Page, filter = "") {
        history.pushState(null, "", link(page, filter));
        setLocation({ page, filter });
        window.scrollTo(0, 0);
    }

    function setFilter(filter: string) {
        history.replaceState(null, "", link(location.page, filter));
        setLocation({ ...location, filter });
    }

    return (
        <NavigationContext.Provider value={{ ...location, navigate, setFilter }}>{children}</NavigationContext.Provider>
    );
}

export function useNavigation() {
    const value = useContext(NavigationContext);
    if (!value) throw new Error("Missing NavigationProvider");
    return value;
}

interface LinkProps {
    to: Page;
    filter?: string;
    children: ReactNode;
    className?: string;
    onNavigate?: () => void;
}

export function Link({ to, filter, children, className, onNavigate }: LinkProps) {
    const { page, navigate } = useNavigation();
    return (
        <a
            href={link(to, filter)}
            className={className}
            aria-current={to === page ? "page" : undefined}
            onClick={(event) => {
                if (event.button !== 0 || event.ctrlKey || event.metaKey || event.altKey || event.shiftKey) return;
                event.preventDefault();
                navigate(to, filter);
                onNavigate?.();
            }}
        >
            {children}
        </a>
    );
}
